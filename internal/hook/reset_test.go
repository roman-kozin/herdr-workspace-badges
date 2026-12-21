package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func resetFixture() *testAPI {
	return &testAPI{
		ws: []obj{ws("b", 1, nil), tree(ws("a", 1, tokens{stateKey: "6:pinned", "foreign": "root"}), "repo", false), tree(ws("child", 1, nil), "repo", true)},
		ps: []obj{pn("pa", "a", "1", nil), pn("pc", "child", "2", tokens{"wsb_06": "■", "foreign": "pane"}), pn("pb", "b", "3", nil)},
	}
}

func TestResetAssignments(t *testing.T) {
	a, b := resetFixture(), resetFixture()
	socket := a.serve(t)["HERDR_SOCKET_PATH"]
	b.serve(t)
	confirm := func(roots, pins int) error {
		if roots != 2 || pins != 1 {
			t.Fatalf("preflight counts = %d, %d", roots, pins)
		}
		refreshJournal(t, a)
		// The prompt must not hold or create a writer lock.
		held, err := lock(context.Background(), filepath.Dir(socket), socket)
		if err != nil {
			t.Fatal(err)
		}
		held.Close()
		return nil
	}
	changed, err := ResetCLI(context.Background(), socket, confirm)
	if err != nil || !changed {
		t.Fatalf("changed=%t err=%v", changed, err)
	}
	a.check(t, 0, -1, stateKey, "2:auto")
	a.check(t, 1, -1, stateKey, "1:auto")
	a.check(t, 1, -1, "wsb_01", "■")
	a.check(t, 1, -1, "foreign", "root")
	a.check(t, 2, -1, stateKey, "")
	a.check(t, 0, 0, "wsb_01", "■")
	a.check(t, 0, 1, "wsb_06", "")
	a.check(t, 0, 1, "wsb_01", "■")
	a.check(t, 0, 1, "foreign", "pane")
	a.check(t, 0, 2, "wsb_02", "■")
	b.check(t, 1, -1, stateKey, "6:pinned")
	b.check(t, 0, 1, "wsb_06", "■")
	refreshJournal(t, b)
	want := []string{"workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata", "pane.report_metadata"}
	refreshJournal(t, a, want...)
	changed, err = ResetCLI(context.Background(), socket, func(roots, pins int) error {
		if roots != 2 || pins != 0 {
			t.Fatalf("repeat counts = %d, %d", roots, pins)
		}
		return nil
	})
	if err != nil || changed {
		t.Fatalf("noop changed=%t err=%v", changed, err)
	}
	refreshJournal(t, a, want...)
}

func TestResetRefusals(t *testing.T) {
	for _, name := range []string{"cancel", "foreign drift", "endpoint changed", "busy lock", "wrong old projection", "unmarked projection", "incomplete", "prepatch drift"} {
		t.Run(name, func(t *testing.T) {
			a := resetFixture()
			var he *sessionLock
			cancelled := errors.New("cancelled")
			switch name {
			case "wrong old projection":
				a.ps[1]["tokens"] = tokens{"wsb_01": "■"} // matches the new but not old assignment
			case "unmarked projection":
				a.ps[2]["tokens"] = tokens{"wsb_02": "■"}
			case "incomplete":
				a.ws[0]["pane_count"] = 0
			case "prepatch drift":
				a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
					if method == "session.snapshot" && a.calls == 3 {
						a.ps[1]["tokens"].(tokens)["foreign"] = "changed"
					}
					return nil, false
				}
			}
			socket := a.serve(t)["HERDR_SOCKET_PATH"]
			prompted := false
			changed, err := ResetCLI(context.Background(), socket, func(_, _ int) error {
				prompted = true
				switch name {
				case "cancel":
					return cancelled
				case "foreign drift":
					a.mu.Lock()
					a.ps[1]["tokens"].(tokens)["foreign"] = "changed"
					a.mu.Unlock()
				case "endpoint changed":
					if err := os.Rename(socket, socket+".old"); err != nil {
						t.Fatal(err)
					}
				case "busy lock":
					var err error
					he, err = lock(context.Background(), filepath.Dir(socket), socket)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { he.Close() })
				}
				return nil
			})
			if changed || err == nil {
				t.Fatalf("changed=%t err=%v", changed, err)
			}
			badPreflight := name == "wrong old projection" || name == "unmarked projection" || name == "incomplete"
			if prompted == badPreflight {
				t.Fatalf("prompted=%t err=%v", prompted, err)
			}
			if (name == "foreign drift" || name == "prepatch drift") && !errors.Is(err, errStale) {
				t.Fatalf("got %v", err)
			}
			if name == "cancel" && !errors.Is(err, cancelled) {
				t.Fatalf("got %v", err)
			}
			if name == "endpoint changed" && !errors.Is(err, errEndpoint) {
				t.Fatalf("got %v", err)
			}
			refreshJournal(t, a)
		})
	}
}

func TestResetAttemptedWriteFailure(t *testing.T) {
	for _, name := range []string{"rejected first write", "lost first response", "readback drift"} {
		t.Run(name, func(t *testing.T) {
			a := &testAPI{ws: []obj{ws("a", 0, nil)}, ps: []obj{}}
			a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
				if method == "workspace.report_metadata" {
					switch name {
					case "rejected first write":
						return "test_rejection", true
					case "lost first response":
						return nil, true
					}
				}
				if name == "readback drift" && a.calls == 5 {
					a.ws[0]["tokens"].(tokens)["foreign"] = "late"
				}
				return nil, false
			}
			socket := a.serve(t)["HERDR_SOCKET_PATH"]
			changed, err := ResetCLI(context.Background(), socket, func(_, _ int) error { return nil })
			if changed || err == nil || !strings.Contains(err.Error(), "outcome may be partial or unknown") {
				t.Fatalf("changed=%t err=%v", changed, err)
			}
			refreshJournal(t, a, "workspace.report_metadata")
		})
	}
}
