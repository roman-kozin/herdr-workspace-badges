package hook

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestState(t *testing.T) {
	for _, s := range []string{"1:auto", "5:pinned", fmt.Sprintf("%d:auto", math.MaxInt)} {
		a, ok := parseState(s)
		if !ok || formatState(a) != s {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"0:auto", "01:auto", "+1:auto", "-1:auto", " 1:auto", "1:PINNED", "1:pin", "1:auto ", "1:auto:extra", fmt.Sprintf("%d0:auto", math.MaxInt)} {
		if _, ok := parseState(s); ok {
			t.Fatal(s)
		}
	}
}

type obj = map[string]any

func nonnil(t tokens) tokens {
	if t == nil {
		return tokens{}
	}
	return t
}
func ws(id string, count int, t tokens) obj {
	return obj{"workspace_id": id, "pane_count": count, "tokens": nonnil(t)}
}
func pn(id, wid, terminal string, t tokens) obj {
	return obj{"pane_id": id, "workspace_id": wid, "tab_id": wid + ":t1", "terminal_id": terminal, "tokens": nonnil(t)}
}
func tree(w obj, key string, linked bool) obj {
	w["worktree"] = obj{"repo_key": key, "is_linked_worktree": linked}
	return w
}

type dropReply struct{}
type rawReply func(string) string

type testAPI struct {
	mu            sync.Mutex
	ws, ps        []obj
	calls, writes int
	mutations     []string
	focus         PopupTarget
	intercept     func(*testAPI, string, obj) (any, bool)
}

func (a *testAPI) result(method string, p obj) (any, bool) {
	if a.intercept != nil {
		if r, use := a.intercept(a, method, p); use {
			return r, true
		}
	}
	if method == "session.snapshot" {
		ts := []obj{}
		for _, w := range a.ws {
			id := w["workspace_id"].(string)
			ts = append(ts, obj{"tab_id": id + ":t1", "workspace_id": id})
		}
		return obj{"type": "session_snapshot", "snapshot": obj{"version": "0.9.5", "protocol": 22, "workspaces": a.ws, "panes": a.ps, "tabs": ts, "agents": []any{}, "layouts": []any{}, "focused_workspace_id": a.focus.Workspace, "focused_tab_id": a.focus.Tab, "focused_pane_id": a.focus.Pane}}, true
	}
	var rows []obj
	var field string
	switch method {
	case "workspace.report_metadata":
		rows = a.ws
		field = "workspace_id"
	case "pane.report_metadata":
		rows = a.ps
		field = "pane_id"
	default:
		return nil, false
	}
	for _, v := range rows {
		if v[field] == p[field] {
			tk := v["tokens"].(tokens)
			if tk == nil {
				tk = make(tokens)
				v["tokens"] = tk
			}
			for k, value := range p["tokens"].(map[string]any) {
				if value == nil {
					delete(tk, k)
				} else {
					tk[k] = value.(string)
				}
			}
			return obj{"type": "ok"}, true
		}
	}
	return method[:strings.IndexByte(method, '.')] + "_not_found", true
}

func (a *testAPI) serve(t *testing.T) map[string]string {
	t.Helper()
	// Keep the address short even when the checkout or Go TMPDIR is deep.
	dir, err := os.MkdirTemp("", "wsb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { l.Close(); <-done })
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			func() {
				defer c.Close()
				c.SetDeadline(time.Now().Add(time.Second))
				var r struct {
					ID, Method string
					Params     obj
				}
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil || json.Unmarshal(line, &r) != nil {
					return
				}
				a.mu.Lock()
				defer a.mu.Unlock()
				a.calls++
				if r.Method != "session.snapshot" {
					a.writes++
					a.mutations = append(a.mutations, r.Method)
				}
				value, send := a.result(r.Method, r.Params)
				if _, drop := value.(dropReply); !send || drop {
					return
				}
				if raw, ok := value.(rawReply); ok {
					fmt.Fprintln(c, raw(r.ID))
					return
				}
				if s, ok := value.(string); ok {
					json.NewEncoder(c).Encode(obj{"id": r.ID, "error": obj{"code": s, "message": "do not print"}})
					return
				}
				json.NewEncoder(c).Encode(obj{"id": r.ID, "result": value})
			}()
		}
	}()
	return map[string]string{"HERDR_SOCKET_PATH": path, "HERDR_PLUGIN_STATE_DIR": dir, "HERDR_PLUGIN_CONFIG_DIR": dir}
}

func invoke(env map[string]string, name, wid string, data obj) error {
	return invokeWithYield(env, name, wid, data, yieldCreation)
}

func invokeWithYield(env map[string]string, name, wid string, data obj, yield func(context.Context)) error {
	source, correlation := "api", name
	var body []byte
	if name == "startup" {
		source, correlation = "startup", "plugin.startup"
	} else {
		if data == nil {
			data = obj{}
		}
		data["type"] = strings.ReplaceAll(name, ".", "_")
		body, _ = json.Marshal(obj{"event": data["type"], "data": data})
	}
	c, _ := json.Marshal(obj{"invocation_source": source, "correlation_id": correlation, "workspace_id": wid})
	return runWithYield(func(k string) string {
		switch k {
		case "HERDR_PLUGIN_EVENT":
			return name
		case "HERDR_PLUGIN_CONTEXT_JSON":
			return string(c)
		case "HERDR_PLUGIN_EVENT_JSON":
			return string(body)
		default:
			return env[k]
		}
	}, os.Getpid(), yield)
}
func startup(env map[string]string) error { return invoke(env, "startup", "", nil) }
func (a *testAPI) check(t *testing.T, w, p int, k, v string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, i := a.ws, w
	if p >= 0 {
		rows, i = a.ps, p
	}
	if got := rows[i]["tokens"].(tokens)[k]; got != v {
		t.Fatalf("token %s: got %q; want %q", k, got, v)
	}
}

func TestStartupAndEvents(t *testing.T) {
	a := testAPI{ws: []obj{ws("a", 1, tokens{"other": "kept"}), ws("b", 1, tokens{stateKey: "5:pinned"})}, ps: []obj{pn("p", "a", "1", nil), pn("q", "b", "2", nil)}}
	env := a.serve(t)
	if err := startup(env); err != nil {
		t.Fatal(err)
	}
	first := a.auto(t, 0, 0)
	a.check(t, 0, -1, "other", "kept")
	a.check(t, 1, -1, stateKey, "5:pinned")
	a.check(t, 0, 1, "wsb_05", "■")
	a.mu.Lock()
	before := a.writes
	a.mu.Unlock()
	if err := invoke(env, "pane.created", "a", obj{"pane": pn("p", "a", "1", nil)}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	if a.writes != before {
		t.Error("repeat patched")
	}
	a.ws = append(a.ws, ws("c", 1, nil))
	a.ps = append(a.ps, pn("r", "c", "3", nil))
	a.mu.Unlock()
	if err := invokeWithYield(env, "pane.created", "c", obj{"pane": pn("r", "c", "3", nil)}, func(context.Context) {}); !errors.Is(err, errUnresolved) {
		t.Fatalf("blank root: %v", err)
	}
	if err := invoke(env, "workspace.created", "c", obj{"workspace": obj{"workspace_id": "c"}}); err != nil {
		t.Fatal(err)
	}
	second := a.auto(t, 2, 2)
	if (first.Slot-1)%8 == (second.Slot-1)%8 {
		t.Fatal("new root did not use a free color")
	}
	// Deliberately skip the split event. The next unrelated hook sees all panes.
	a.mu.Lock()
	a.ws[2]["pane_count"] = 2
	a.ps = append(a.ps, pn("s", "c", "4", nil))
	a.mu.Unlock()
	if err := invoke(env, "pane.agent_status_changed", "b", obj{"pane_id": "q", "workspace_id": "b", "agent_status": "working"}); err != nil {
		t.Fatal(err)
	}
	if a.auto(t, 2, 2, 3) != second {
		t.Fatal("existing assignment changed")
	}
}

func TestPaneCreationYield(t *testing.T) {
	for _, tc := range []struct {
		name   string
		yield  bool
		marked bool
		want   error
	}{
		{"pane first", true, true, nil},
		{"workspace first", false, true, nil},
		{"no companion", true, false, errUnresolved},
		{"damaged root", false, false, errUnresolved},
		{"lost projection", false, false, errUnresolved},
		{"second blank root", false, false, errUnresolved},
		{"stale payload", false, false, errUnresolved},
		{"terminal changed", true, true, errUnresolved},
		{"pane moved", true, true, errUnresolved},
		{"role changed", true, true, errUnresolved},
		{"partial readback", true, true, errUnresolved},
		{"endpoint changed", true, false, errEndpoint},
		{"relock refused", true, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testAPI{ws: []obj{ws("a", 1, nil)}, ps: []obj{pn("p", "a", "1", nil)}}
			payload := pn("p", "a", "1", nil)
			switch tc.name {
			case "damaged root":
				a.ws[0]["tokens"] = tokens{stateKey: "broken"}
			case "lost projection":
				a.ps[0]["tokens"] = tokens{"wsb_01": "■"}
			case "second blank root":
				a.ws = append(a.ws, ws("b", 0, nil))
			case "stale payload":
				payload["tab_id"] = "wrong"
			}
			env := a.serve(t)
			mark := func() {
				t.Helper()
				if err := invoke(env, "workspace.created", "a", obj{"workspace": ws("a", 1, nil)}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "workspace first" {
				mark()
			}
			var held *sessionLock
			path := env["HERDR_SOCKET_PATH"]
			yields := 0
			err := invokeWithYield(env, "pane.created", "a", obj{"pane": payload}, func(ctx context.Context) {
				yields++
				a.mu.Lock()
				before := a.writes
				a.mu.Unlock()
				if before != 0 {
					t.Fatal("pane hook attempted mutation before yielding")
				}
				if tc.marked {
					// A second handler must acquire the real lock while the first is paused.
					mark()
				}
				switch tc.name {
				case "endpoint changed":
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
				case "relock refused":
					var err error
					held, err = lock(ctx, env["HERDR_PLUGIN_STATE_DIR"], path)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if held != nil {
							held.Close()
						}
					})
				default:
					a.mu.Lock()
					defer a.mu.Unlock()
					switch tc.name {
					case "terminal changed":
						a.ps[0]["terminal_id"] = "2"
					case "pane moved":
						a.ws[0]["pane_count"] = 0
						a.ws = append(a.ws, ws("b", 1, tokens{stateKey: "2:auto", "wsb_02": "■"}))
						a.ps[0] = pn("p", "b", "1", tokens{"wsb_02": "■"})
					case "role changed":
						tree(a.ws[0], "repo", false)
					case "partial readback":
						a.ps[0]["tokens"] = tokens{}
					}
				}
			})
			if tc.name == "relock refused" {
				if err == nil || err.Error() != "unsafe or busy session lock" {
					t.Fatalf("relock: %v", err)
				}
				held.Close()
				held = nil
			} else if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if (yields == 1) != tc.yield || yields > 1 {
				t.Fatalf("yields: %d", yields)
			}
			lockfile, err := lock(context.Background(), env["HERDR_PLUGIN_STATE_DIR"], path)
			if err != nil {
				t.Fatal("lock leaked:", err)
			}
			lockfile.Close()
			a.mu.Lock()
			defer a.mu.Unlock()
			var want []string
			if tc.marked {
				want = []string{"workspace.report_metadata", "pane.report_metadata"}
			}
			if !slices.Equal(a.mutations, want) {
				t.Fatalf("mutation journal: %v, want %v", a.mutations, want)
			}
		})
	}
}

func TestMoveAndRoles(t *testing.T) {
	a := testAPI{ws: []obj{tree(ws("a", 1, nil), "repo", false), tree(ws("b", 1, nil), "repo", true), ws("c", 1, nil)}, ps: []obj{pn("p", "a", "1", nil), pn("q", "b", "2", nil), pn("r", "c", "3", nil)}}
	env := a.serve(t)
	if err := startup(env); err != nil {
		t.Fatal(err)
	}
	a.check(t, 1, -1, stateKey, "")
	first, source := a.auto(t, 0, 0, 1), a.auto(t, 2, 2)
	key, value := marker(source)
	a.mu.Lock()
	a.ws = append(a.ws, tree(ws("d", 0, nil), "repo", false))
	a.mu.Unlock()
	if err := invoke(env, "workspace.created", "d", obj{"workspace": obj{"workspace_id": "d", "worktree": obj{"repo_key": "repo", "is_linked_worktree": false}}}); !errors.Is(err, errUnresolved) {
		t.Fatal(err)
	}
	a.check(t, 3, -1, stateKey, "")
	if a.auto(t, 0, 0, 1) != first {
		t.Fatal("ambiguity changed the live assignment")
	}
	a.mu.Lock()
	a.ws = a.ws[:3]
	a.mu.Unlock()
	if err := invoke(env, "workspace.closed", "d", obj{"workspace_id": "d"}); err != nil {
		t.Fatal(err)
	}
	a.auto(t, 0, 0, 1)
	a.mu.Lock()
	a.ws[2]["pane_count"] = 0
	a.ws[0]["pane_count"] = 2
	a.ps[2] = pn("p2", "a", "3", tokens{key: value, "foreign": "stay"})
	a.mu.Unlock()
	moved := obj{"pane": pn("p2", "a", "3", tokens{key: value}), "previous_pane_id": "r", "previous_workspace_id": "c"}
	for i := 0; i < 2; i++ {
		if err := invoke(env, "pane.moved", "a", moved); err != nil {
			t.Fatal(err)
		}
	}
	if a.auto(t, 0, 0, 1, 2) != first {
		t.Fatal("move changed the destination assignment")
	}
	a.check(t, 0, 2, "foreign", "stay")
}

func TestRefusals(t *testing.T) {
	for _, name := range []string{"disconnect", "malformed", "stale", "duplicate", "foreign", "capacity", "partial", "replans"} {
		t.Run(name, func(t *testing.T) {
			a := testAPI{ws: []obj{ws("a", 1, nil)}, ps: []obj{pn("p", "a", "1", nil)}}
			wantWrites := 0
			switch name {
			case "duplicate":
				a.ws[0]["tokens"] = tokens{stateKey: "1:auto"}
				a.ws = append(a.ws, ws("b", 0, tokens{stateKey: "1:pinned"}))
			case "foreign":
				a.ws[0]["tokens"] = tokens{"wsb_01": "external"}
			case "capacity":
				tk := tokens{}
				for i := 0; i < 31; i++ {
					tk[fmt.Sprint(i)] = "other"
				}
				a.ws[0]["tokens"] = tk
			case "partial":
				wantWrites = 2
			case "replans":
				wantWrites = 3
				for _, id := range []string{"b", "c", "d"} {
					a.ws = append(a.ws, ws(id, 1, nil))
					a.ps = append(a.ps, pn(id, id, id, nil))
				}
			}
			a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
				switch name {
				case "disconnect":
					if a.calls == 1 {
						return brokenFrame{}, true
					}
				case "malformed":
					if a.calls == 1 {
						return obj{"type": "session_snapshot"}, true
					}
				case "stale":
					if a.calls == 2 {
						a.ws[0]["tokens"] = tokens{stateKey: "2:pinned"}
					}
				case "partial":
					if method == "pane.report_metadata" {
						return "workspace_not_found", true
					}
				case "replans":
					if method == "workspace.report_metadata" {
						a.ws = a.ws[1:]
						a.ps = a.ps[1:]
						return "workspace_not_found", true
					}
				}
				return nil, false
			}
			err := startup(a.serve(t))
			if err == nil {
				t.Fatal("expected refusal")
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.writes != wantWrites {
				t.Fatalf("wrote %d, want %d (%v)", a.writes, wantWrites, err)
			}
			switch name {
			case "malformed":
				if !errors.Is(err, errWire) || err.Error() != "snapshot: invalid API response" {
					t.Fatal(err)
				}
			case "disconnect":
				if !errors.Is(err, errEndpoint) || a.calls != 1 {
					t.Fatal(err, a.calls)
				}
			case "replans":
				if !strings.Contains(err.Error(), "limit") {
					t.Fatal(err)
				}
			case "partial":
				if !strings.Contains(err.Error(), "confirmed writes") {
					t.Fatal(err)
				}
			}
		})
	}
}

type brokenFrame struct{}

func (brokenFrame) MarshalJSON() ([]byte, error) { return nil, errors.New("no frame") }

func TestSessionLock(t *testing.T) {
	a := testAPI{ws: []obj{ws("a", 0, nil)}, ps: []obj{}}
	b := testAPI{ws: []obj{ws("a", 0, nil)}, ps: []obj{}}
	ea, eb := a.serve(t), b.serve(t)
	eb["HERDR_PLUGIN_STATE_DIR"] = ea["HERDR_PLUGIN_STATE_DIR"]
	held, err := lock(context.Background(), ea["HERDR_PLUGIN_STATE_DIR"], ea["HERDR_SOCKET_PATH"])
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := startup(eb); err != nil {
		t.Fatal(err)
	}
	if err := startup(ea); err == nil || !strings.Contains(err.Error(), "lock") {
		t.Fatal(err)
	}
	a.mu.Lock()
	calls := a.calls
	a.mu.Unlock()
	if calls != 0 {
		t.Fatal("lock did not stop RPC")
	}
	held.Close()
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { errs <- startup(ea) }()
	}
	for i := 0; i < 2; i++ {
		if e := <-errs; e != nil {
			t.Fatal(e)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.writes != 1 {
		t.Fatalf("writes: %d", a.writes)
	}
}
