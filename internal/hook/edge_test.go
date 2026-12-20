package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWireValidation(t *testing.T) {
	for _, raw := range []string{`{"id":"a","ID":"b"}`, `{"tokens":{"wsb_01":"■","wsb_01":"◆"}}`, `{} {}`, `{"id":}`} {
		var x any
		if decode([]byte(raw), &x) == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestCreationAndPromotionLimits(t *testing.T) {
	for _, mode := range []string{"demote", "promote", "lost source", "obsolete creation"} {
		t.Run(mode, func(t *testing.T) {
			a := testAPI{ws: []obj{tree(ws("b", 1, nil), "repo", true)}, ps: []obj{pn("q", "b", "1", tokens{"wsb_05": "■"})}}
			primary := tree(ws("a", 0, tokens{stateKey: "5:pinned", "wsb_05": "■"}), "repo", false)
			env := a.serve(t)
			switch mode {
			case "promote":
				if err := invoke(env, "workspace.closed", "a", obj{"workspace_id": "a", "workspace": primary}); err != nil {
					t.Fatal(err)
				}
				a.check(t, 0, -1, stateKey, "1:auto")
				a.check(t, 0, 0, "wsb_01", "■")
			case "demote":
				a.mu.Lock()
				a.ws[0]["tokens"] = tokens{stateKey: "5:pinned", "wsb_05": "■"}
				a.ws = append(a.ws, tree(ws("a", 0, nil), "repo", false))
				a.mu.Unlock()
				if err := invoke(env, "workspace.created", "a", obj{"workspace": tree(ws("a", 0, nil), "repo", false)}); err != nil {
					t.Fatal(err)
				}
				a.check(t, 0, -1, stateKey, "")
				a.check(t, 1, -1, stateKey, "1:auto")
				a.check(t, 0, 0, "wsb_01", "■")
			case "lost source":
				moved := obj{"pane": pn("q", "b", "1", tokens{"wsb_05": "■"}), "previous_pane_id": "p", "previous_workspace_id": "a", "closed_workspace_id": "a"}
				if err := invoke(env, "pane.moved", "b", moved); !errors.Is(err, errUnresolved) {
					t.Fatal(err)
				}
				a.check(t, 0, 0, "wsb_05", "■")
			case "obsolete creation":
				if err := invoke(env, "workspace.created", "b", obj{"workspace": ws("b", 1, nil)}); !errors.Is(err, errUnresolved) {
					t.Fatal(err)
				}
				a.check(t, 0, -1, stateKey, "")
			}
		})
	}
}

func TestPaneDisappearance(t *testing.T) {
	for _, vanishes := range []bool{false, true} {
		a := testAPI{ws: []obj{ws("a", 1, nil)}, ps: []obj{pn("p", "a", "1", nil)}}
		a.intercept = func(a *testAPI, m string, _ obj) (any, bool) {
			if m != "pane.report_metadata" {
				return nil, false
			}
			if vanishes {
				a.ws[0]["pane_count"] = 0
				a.ps = a.ps[:0]
			}
			return "pane_not_found", true
		}
		if err := startup(a.serve(t)); (err == nil) != vanishes {
			t.Fatal(vanishes, err)
		}
		a.mu.Lock()
		if a.writes != 2 {
			t.Error(a.writes)
		}
		a.mu.Unlock()
		a.check(t, 0, -1, stateKey, "1:auto")
	}
}

func TestEndpointAndLockRefusal(t *testing.T) {
	a := testAPI{ws: []obj{}, ps: []obj{}}
	env := a.serve(t)
	path := env["HERDR_SOCKET_PATH"]
	info, err := securePath(path, os.ModeSocket)
	if err != nil {
		t.Fatal(err)
	}
	e := endpoint{path: path, inode: info, parent: os.Getpid()}
	alias := filepath.Join(filepath.Dir(path), "alias")
	if err = os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	env["HERDR_SOCKET_PATH"] = alias
	if err = startup(env); !errors.Is(err, errEndpoint) {
		t.Fatal(err)
	}
	env["HERDR_SOCKET_PATH"] = path
	held, err := lock(context.Background(), env["HERDR_PLUGIN_STATE_DIR"], path)
	if err != nil {
		t.Fatal(err)
	}
	lockName := held.Name()
	held.Close()
	if err = os.Remove(lockName); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(path, lockName); err != nil {
		t.Fatal(err)
	}
	if err = startup(env); err == nil {
		t.Fatal("accepted symlink lock")
	}
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err = e.check(); !errors.Is(err, errEndpoint) {
		t.Fatal(err)
	}
}
