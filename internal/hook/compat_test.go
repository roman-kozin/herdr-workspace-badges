package hook

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func compatReply(version, protocol any, spaces []obj) obj {
	return obj{"type": "session_snapshot", "snapshot": obj{
		"version": version, "protocol": protocol, "workspaces": spaces, "panes": []obj{}, "tabs": []obj{},
	}}
}

func TestSnapshotCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name              string
		version, protocol any
		alter             func(obj) any
		mismatch          bool
	}{
		{name: "baseline", version: "0.9.5", protocol: 22},
		{name: "conditional", version: "0.9.6", protocol: 22},
		{name: "unsupported", version: "0.9.6", protocol: 23, mismatch: true},
		{name: "blank version", version: "", protocol: 23},
		{name: "unsafe version", version: "private\nmessage", protocol: 23},
		{name: "invalid semver", version: "0.9.6-01", protocol: 23},
		{name: "wrong version type", version: 956, protocol: 23},
		{name: "missing protocol", version: "0.9.6", alter: func(r obj) any { delete(r["snapshot"].(obj), "protocol"); return r }},
		{name: "null protocol", version: "0.9.6"},
		{name: "negative protocol", version: "0.9.6", protocol: -23},
		{name: "zero protocol", version: "0.9.6", protocol: 0},
		{name: "string protocol", version: "0.9.6", protocol: "23"},
		{name: "bool protocol", version: "0.9.6", protocol: true},
		{name: "float protocol", version: "0.9.6", protocol: json.Number("23.0")},
		{name: "overflow protocol", version: "0.9.6", protocol: json.Number("9223372036854775808")},
		{name: "wrong type", version: "0.9.6", protocol: 23, alter: func(r obj) any { r["type"] = "private"; return r }},
		{name: "missing list", version: "0.9.6", protocol: 23, alter: func(r obj) any { delete(r["snapshot"].(obj), "panes"); return r }},
		{name: "incomplete", version: "0.9.6", protocol: 23, alter: func(r obj) any { r["snapshot"].(obj)["workspaces"] = []obj{ws("private", 1, nil)}; return r }},
		{name: "wrong reply ID", version: "0.9.6", protocol: 23, alter: func(r obj) any {
			return rawReply(func(string) string { b, _ := json.Marshal(obj{"id": "private", "result": r}); return string(b) })
		}},
		{name: "result and error", version: "0.9.6", protocol: 23, alter: func(r obj) any {
			return rawReply(func(id string) string {
				b, _ := json.Marshal(obj{"id": id, "result": r, "error": nil})
				return string(b)
			})
		}},
		{name: "invalid JSON", alter: func(obj) any { return rawReply(func(string) string { return `{"private":` }) }},
		{name: "ambiguous fields", alter: func(obj) any {
			return json.RawMessage(`{"type":"session_snapshot","snapshot":{"version":"0.9.6","protocol":22,"Protocol":23,"tabs":[],"panes":[],"workspaces":[]}}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &testAPI{intercept: func(_ *testAPI, _ string, _ obj) (any, bool) {
				r := compatReply(tc.version, tc.protocol, []obj{})
				if tc.alter != nil {
					return tc.alter(r), true
				}
				return r, true
			}}
			err := startup(a.serve(t))
			var mismatch protocolMismatch
			switch tc.name {
			case "baseline", "conditional":
				if err != nil {
					t.Fatal(err)
				}
			default:
				if tc.mismatch {
					if !errors.As(err, &mismatch) || mismatch.actual != 23 {
						t.Fatal(err)
					}
				} else if !errors.Is(err, errWire) || errors.As(err, &mismatch) || strings.Contains(err.Error(), "private") {
					t.Fatal(err)
				}
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if tc.mismatch && !slices.Equal(a.mutations, []string{"notification.show"}) || !tc.mismatch && len(a.mutations) != 0 {
				t.Fatal(a.mutations)
			}
		})
	}
}

func TestMismatchTriggers(t *testing.T) {
	for _, mode := range []string{"startup", "refresh", "clear", "event", "cli", "reset", "doctor", "wrong-peer", "transport"} {
		t.Run(mode, func(t *testing.T) {
			var path string
			a := &testAPI{intercept: func(_ *testAPI, method string, params obj) (any, bool) {
				if method == "session.snapshot" {
					if mode == "transport" {
						return dropReply{}, true
					}
					return compatReply("0.9.6", 23, []obj{}), true
				}
				if method == "notification.show" {
					ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
					defer cancel()
					held, err := lock(ctx, filepath.Dir(path), path)
					if err != nil {
						t.Error("notification arrived before lock release:", err)
					} else {
						held.Close()
					}
					if len(params) != 3 || params["sound"] != "none" || params["title"] != "Herdr Workspace Badges" || params["body"] != (protocolMismatch{23}).Error() {
						t.Error("unexpected toast payload", params)
					}
					switch mode {
					case "refresh":
						return "method_not_found", true
					case "clear":
						return obj{"type": "notification_show", "shown": false, "reason": "busy"}, true
					default:
						return nil, false
					}
				}
				return nil, false
			}}
			env := a.serve(t)
			a.mu.Lock()
			path = env["HERDR_SOCKET_PATH"]
			a.mu.Unlock()
			ctx := context.Background()
			var err error
			switch mode {
			case "startup":
				err = startup(env)
			case "refresh", "transport":
				err = Refresh(ctx, path, os.Getpid())
			case "clear":
				err = Clear(ctx, path, os.Getpid(), false)
			case "event":
				err = invoke(env, "workspace.updated", "w", obj{"workspace": ws("w", 0, nil)})
			case "cli":
				err = ClearCLI(ctx, path, false)
			case "reset":
				_, err = ResetCLI(ctx, path, func(int, int) error { t.Error("mismatch prompted Reset"); return nil })
			case "doctor":
				_, reason := Inspect(ctx, path, os.Getpid(), false)
				if reason != (protocolMismatch{23}).Error() {
					t.Fatal(reason)
				}
			case "wrong-peer":
				err = Refresh(ctx, path, os.Getpid()+1)
			}
			if mode == "transport" || mode == "wrong-peer" {
				if !errors.Is(err, errEndpoint) {
					t.Fatal(err)
				}
			} else if mode != "doctor" {
				var mismatch protocolMismatch
				if !errors.As(err, &mismatch) || mismatch.actual != 23 || strings.Contains(err.Error(), "do not print") {
					t.Fatal(err)
				}
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			want := []string(nil)
			if mode == "startup" || mode == "refresh" || mode == "clear" {
				want = []string{"notification.show"}
			}
			if !slices.Equal(a.mutations, want) {
				t.Fatal(a.mutations)
			}
		})
	}
}

func TestMismatchNotificationUsesRemainingDeadline(t *testing.T) {
	release := make(chan struct{})
	a := &testAPI{intercept: func(_ *testAPI, method string, _ obj) (any, bool) {
		if method == "session.snapshot" {
			return compatReply("0.9.6", 23, []obj{}), true
		}
		<-release // No toast response until the caller has returned.
		return dropReply{}, true
	}}
	path := a.serve(t)["HERDR_SOCKET_PATH"]
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	err := Refresh(ctx, path, os.Getpid())
	elapsedPastDeadline := time.Since(deadline)
	close(release)
	var m protocolMismatch
	if !errors.As(err, &m) || elapsedPastDeadline < 0 || elapsedPastDeadline >= time.Second {
		t.Fatalf("err=%v, elapsed past deadline=%v", err, elapsedPastDeadline)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !slices.Equal(a.mutations, []string{"notification.show"}) {
		t.Fatal(a.mutations)
	}
}

func TestMismatchDuringPlan(t *testing.T) {
	for _, phase := range []string{"prepatch", "readback", "failed write readback", "malformed write readback"} {
		t.Run(phase, func(t *testing.T) {
			a := &testAPI{ws: []obj{ws("w", 0, nil)}, ps: []obj{}, intercept: func(a *testAPI, method string, _ obj) (any, bool) {
				if method == "session.snapshot" && (a.calls == 2 && phase == "prepatch" || a.calls == 4) {
					return compatReply("0.9.6", 23, a.ws), true
				}
				if method == "workspace.report_metadata" {
					switch phase {
					case "failed write readback":
						return "private", true
					case "malformed write readback":
						return obj{"type": "private"}, true
					}
				}
				return nil, false
			}}
			err := startup(a.serve(t))
			var m protocolMismatch
			if !errors.As(err, &m) || m.actual != 23 || !strings.Contains(err.Error(), strings.Fields(phase)[len(strings.Fields(phase))-1]) ||
				strings.Contains(err.Error(), "partial or unknown") != (phase != "prepatch") || strings.Contains(err.Error(), "private") {
				t.Fatal(err)
			}
			want := []string{"notification.show"}
			if phase == "malformed write readback" {
				want = nil
			}
			if phase != "prepatch" {
				want = append([]string{"workspace.report_metadata"}, want...)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if !slices.Equal(a.mutations, want) {
				t.Fatal(a.mutations)
			}
		})
	}
}

func TestNotificationFailClosedAfterMismatch(t *testing.T) {
	for _, mode := range []string{"expired", "replaced socket", "invalid lock"} {
		t.Run(mode, func(t *testing.T) {
			a := &testAPI{ws: []obj{}, ps: []obj{}}
			path := a.serve(t)["HERDR_SOCKET_PATH"]
			e, err := localEndpoint(path, os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err = e.withLockedSnapshot(ctx, true, func(snapshot) error {
				a.mu.Lock()
				a.intercept = func(_ *testAPI, _ string, _ obj) (any, bool) { return compatReply("0.9.6", 23, []obj{}), true }
				a.mu.Unlock()
				_, mismatch := e.snapshot(ctx)
				var changeErr error
				switch mode {
				case "expired":
					cancel()
				case "replaced socket":
					changeErr = os.Rename(path, path+".old")
				case "invalid lock":
					locks, err := filepath.Glob(filepath.Join(filepath.Dir(path), "wsb-*.lock"))
					if err != nil || len(locks) != 1 {
						return errors.New("test lock missing")
					}
					changeErr = os.Remove(locks[0])
				}
				if changeErr != nil {
					return changeErr
				}
				return mismatch
			})
			var m protocolMismatch
			if !errors.As(err, &m) {
				t.Fatal(err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.calls != 2 || len(a.mutations) != 0 {
				t.Fatal(a.calls, a.mutations)
			}
		})
	}
}
