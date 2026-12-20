package hook

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func clearFixture() *testAPI {
	return &testAPI{
		ws: []obj{tree(ws("a", 1, tokens{stateKey: "1:pinned", "wsb_01": "■", "foreign": "root"}), "repo", false),
			tree(ws("b", 1, nil), "repo", true), ws("c", 0, tokens{stateKey: "2:auto", "wsb_02": "■"}), ws("d", 0, nil)},
		ps: []obj{pn("pa", "a", "1", tokens{"wsb_01": "■"}), pn("pb", "b", "2", tokens{"wsb_01": "■", "foreign": "pane"})},
	}
}

func clearTest(env map[string]string, all bool) error {
	return Clear(context.Background(), env["HERDR_SOCKET_PATH"], os.Getpid(), all)
}

func TestClearModes(t *testing.T) {
	for _, mode := range []string{"visible", "all", "all-after-clear"} {
		t.Run(mode, func(t *testing.T) {
			a, other := clearFixture(), clearFixture()
			env, otherEnv := a.serve(t), other.serve(t)
			env["HERDR_PLUGIN_STATE_DIR"] = otherEnv["HERDR_PLUGIN_STATE_DIR"]
			held, err := lock(context.Background(), otherEnv["HERDR_PLUGIN_STATE_DIR"], otherEnv["HERDR_SOCKET_PATH"])
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close()
			var keys []string
			a.intercept = func(_ *testAPI, method string, p obj) (any, bool) {
				if method != "session.snapshot" {
					for k, value := range p["tokens"].(map[string]any) {
						if value != nil {
							t.Error("clear wrote a non-null value")
						}
						keys = append(keys, k)
					}
				}
				return nil, false
			}
			if mode == "all-after-clear" {
				if err := clearTest(env, false); err != nil {
					t.Fatal(err)
				}
			}
			all := mode != "visible"
			for range 2 {
				if err := clearTest(env, all); err != nil {
					t.Fatal(err)
				}
			}
			wantKeys := "wsb_01,wsb_02,wsb_01,wsb_01"
			wantState, wantAuto := "1:pinned", "2:auto"
			if all {
				wantKeys += ",wsb_state,wsb_state"
				wantState, wantAuto = "", ""
			}
			a.mu.Lock()
			gotKeys := strings.Join(keys, ",")
			a.mu.Unlock()
			if gotKeys != wantKeys {
				t.Fatalf("patch order: got %s, want %s", gotKeys, wantKeys)
			}
			a.check(t, 0, -1, stateKey, wantState)
			a.check(t, 2, -1, stateKey, wantAuto)
			a.check(t, 0, -1, "wsb_01", "")
			a.check(t, 2, -1, "wsb_02", "")
			a.check(t, 0, 0, "wsb_01", "")
			a.check(t, 0, 1, "wsb_01", "")
			a.check(t, 0, -1, "foreign", "root")
			a.check(t, 0, 1, "foreign", "pane")
			other.check(t, 0, 1, "wsb_01", "■")
			refreshJournal(t, other)
			if !all {
				a.mu.Lock()
				a.intercept = nil
				a.mu.Unlock()
				if err := refreshTest(env); err != nil {
					t.Fatal(err)
				}
				a.check(t, 0, -1, stateKey, "1:pinned")
				a.check(t, 2, -1, stateKey, "2:auto")
				a.check(t, 0, 1, "wsb_01", "■")
			}
		})
	}
}

func TestClearRefusesWithoutWrites(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testAPI)
	}{
		{"damaged", func(a *testAPI) { a.ws[2]["tokens"].(tokens)[stateKey] = "broken" }},
		{"missing", func(a *testAPI) { delete(a.ws[2]["tokens"].(tokens), stateKey) }},
		{"conflict", func(a *testAPI) { a.ps[1]["tokens"].(tokens)["wsb_01"] = "foreign" }},
		{"reserved", func(a *testAPI) { a.ps[1]["tokens"].(tokens)["wsb_unknown"] = "foreign" }},
		{"duplicate", func(a *testAPI) { a.ws[2]["tokens"].(tokens)[stateKey] = "1:auto" }},
		{"ambiguous", func(a *testAPI) { tree(a.ws[2], "repo", false) }},
		{"linked state", func(a *testAPI) { a.ws[1]["tokens"].(tokens)[stateKey] = "3:auto" }},
		{"pane state", func(a *testAPI) { a.ps[1]["tokens"].(tokens)[stateKey] = "1:pinned" }},
		{"pane orphan", func(a *testAPI) { delete(a.ws[0]["tokens"].(tokens), stateKey) }},
		{"root projection conflict", func(a *testAPI) { a.ws[2]["tokens"].(tokens)["wsb_02"] = "foreign" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := clearFixture()
			tc.change(a)
			env := a.serve(t)
			for _, all := range []bool{false, true} {
				if err := clearTest(env, all); !errors.Is(err, errUnresolved) {
					t.Fatalf("got %v", err)
				}
			}
			refreshJournal(t, a)
		})
	}
}

func TestClearStopsOnRuntimeChanges(t *testing.T) {
	for _, mode := range []string{"stale-before", "stale-after", "partial", "disconnect", "unremoved-projection", "readback"} {
		t.Run(mode, func(t *testing.T) {
			a := clearFixture()
			env := a.serve(t)
			a.mu.Lock()
			a.intercept = func(a *testAPI, method string, p obj) (any, bool) {
				if method == "session.snapshot" && (mode == "stale-before" && a.calls == 2 || mode == "stale-after" && a.calls == 4) {
					a.ws[0]["tokens"].(tokens)["foreign"] = "changed"
				}
				if mode == "partial" && method == "pane.report_metadata" {
					return "pane_not_found", true
				}
				if mode == "unremoved-projection" && method == "pane.report_metadata" && p["pane_id"] == "pb" {
					return obj{"type": "ok"}, true
				}
				if mode == "disconnect" && method == "pane.report_metadata" {
					if err := os.Remove(env["HERDR_SOCKET_PATH"]); err != nil {
						t.Error(err)
					}
					return obj{"type": "ok"}, true
				}
				if mode == "readback" && method == "workspace.report_metadata" {
					if _, present := p["tokens"].(map[string]any)[stateKey]; present {
						return obj{"type": "ok"}, true
					}
				}
				return nil, false
			}
			if mode == "readback" {
				a.ws = a.ws[:2]
			}
			a.mu.Unlock()
			err := clearTest(env, true)
			if err == nil || mode != "stale-before" && !strings.Contains(err.Error(), "incomplete after confirmed writes") {
				t.Fatalf("got %v", err)
			}
			a.check(t, 0, -1, stateKey, "1:pinned")
			switch mode {
			case "stale-before":
				refreshJournal(t, a)
			case "stale-after":
				refreshJournal(t, a, "workspace.report_metadata")
			case "partial", "disconnect":
				refreshJournal(t, a, "workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata")
			case "unremoved-projection":
				if !errors.Is(err, errStale) {
					t.Fatalf("got %v", err)
				}
				a.check(t, 0, 1, "wsb_01", "■")
				refreshJournal(t, a, "workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata")
			case "readback":
				if !strings.Contains(err.Error(), "patch readback differed") {
					t.Fatalf("got %v", err)
				}
			}
		})
	}
}
