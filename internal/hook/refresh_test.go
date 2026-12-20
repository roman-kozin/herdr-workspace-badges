package hook

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

func refreshTest(env map[string]string) error {
	return Refresh(context.Background(), env["HERDR_SOCKET_PATH"], os.Getpid())
}

func refreshJournal(t *testing.T, a *testAPI, want ...string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !slices.Equal(a.mutations, want) {
		t.Fatalf("mutations: got %v, want %v", a.mutations, want)
	}
}

func TestRefreshAssignments(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			a := &testAPI{
				ws: []obj{ws("b", 0, nil), tree(ws("a", 1, tokens{"foreign": "root"}), "repo", false), tree(ws("child", 1, nil), "repo", true)},
				ps: []obj{pn("pa", "a", "1", nil), pn("pc", "child", "2", tokens{"foreign": "linked"})},
			}
			if mixed {
				a.ws = append(a.ws, ws("pin", 1, tokens{stateKey: "1:pinned", "foreign": "pin"}), ws("auto", 0, tokens{stateKey: "3:auto", "wsb_03": "■"}), ws("cleared-auto", 0, tokens{stateKey: "6:auto"}))
				a.ps = append(a.ps, pn("pp", "pin", "3", nil))
			}
			env := a.serve(t)
			if err := refreshTest(env); err != nil {
				t.Fatal(err)
			}
			want := []string{"workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata"}
			first, next := "1", "2"
			if mixed {
				first, next = "2", "4"
				want = []string{"workspace.report_metadata", "workspace.report_metadata", "workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata", "pane.report_metadata", "pane.report_metadata"}
				a.check(t, 3, -1, stateKey, "1:pinned")
				a.check(t, 3, -1, "wsb_01", "■")
				a.check(t, 3, -1, "foreign", "pin")
				a.check(t, 4, -1, stateKey, "3:auto")
				a.check(t, 4, -1, "wsb_03", "■")
				a.check(t, 5, -1, stateKey, "6:auto")
				a.check(t, 5, -1, "wsb_06", "■")
				a.check(t, 0, 2, "wsb_01", "■")
			}
			a.check(t, 0, -1, stateKey, next+":auto")
			a.check(t, 1, -1, stateKey, first+":auto")
			a.check(t, 1, -1, "foreign", "root")
			a.check(t, 2, -1, stateKey, "")
			a.check(t, 2, -1, "wsb_0"+first, "")
			a.check(t, 0, 0, "wsb_0"+first, "■")
			a.check(t, 0, 1, "wsb_0"+first, "■")
			a.check(t, 0, 1, "foreign", "linked")
			refreshJournal(t, a, want...)
			if err := refreshTest(env); err != nil {
				t.Fatal(err)
			}
			refreshJournal(t, a, want...)
		})
	}
}

func TestRefreshRefusals(t *testing.T) {
	full := make(tokens)
	for i := 0; i < maxTokens; i++ {
		full[fmt.Sprintf("foreign_%d", i)] = "keep"
	}
	for _, tc := range []struct {
		name                             string
		root, child, pane                tokens
		duplicate, ambiguous, incomplete bool
	}{
		{name: "inherited marker equal to prospective allocation", pane: tokens{"wsb_01": "■"}},
		{name: "linked workspace marker", child: tokens{"wsb_01": "■"}},
		{name: "lost root state", root: tokens{"wsb_01": "■"}},
		{name: "damaged state", root: tokens{stateKey: "broken"}},
		{name: "conflicting pane", root: tokens{stateKey: "1:pinned"}, pane: tokens{"wsb_02": "■"}},
		{name: "duplicate", root: tokens{stateKey: "1:auto"}, duplicate: true},
		{name: "ambiguous without panes", ambiguous: true},
		{name: "workspace capacity", root: full},
		{name: "pane capacity", pane: full},
		{name: "incomplete", incomplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 1
			if tc.ambiguous || tc.incomplete {
				count = 0
			}
			a := &testAPI{ws: []obj{tree(ws("a", 0, maps.Clone(tc.root)), "repo", false), tree(ws("child", count, maps.Clone(tc.child)), "repo", true), ws("b", 0, tokens{"foreign": "keep"})}, ps: []obj{}}
			if !tc.ambiguous {
				a.ps = []obj{pn("p", "child", "1", maps.Clone(tc.pane))}
			}
			if tc.ambiguous {
				a.ws = append(a.ws, tree(ws("other", 0, nil), "repo", false))
			}
			if tc.duplicate {
				a.ws = append(a.ws, ws("other", 0, tokens{stateKey: "1:pinned"}))
			}
			err := refreshTest(a.serve(t))
			if tc.incomplete {
				if err == nil || !strings.HasPrefix(err.Error(), "snapshot:") {
					t.Fatalf("got %v", err)
				}
			} else if !errors.Is(err, errUnresolved) {
				t.Fatalf("got %v", err)
			}
			refreshJournal(t, a)
		})
	}
}

func TestRefreshStaleAndReadback(t *testing.T) {
	for _, changeAt := range []int{2, 4} {
		t.Run(fmt.Sprint(changeAt), func(t *testing.T) {
			a := &testAPI{ws: []obj{ws("a", 0, nil)}, ps: []obj{}}
			a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
				if a.calls == changeAt && method == "session.snapshot" {
					a.ws[0]["tokens"].(tokens)["foreign"] = "late"
				}
				return nil, false
			}
			err := refreshTest(a.serve(t))
			if changeAt == 2 {
				if !errors.Is(err, errStale) {
					t.Fatalf("got %v", err)
				}
				refreshJournal(t, a)
				a.check(t, 0, -1, stateKey, "")
			} else {
				if err == nil || !strings.Contains(err.Error(), "patch readback differed") {
					t.Fatalf("got %v", err)
				}
				refreshJournal(t, a, "workspace.report_metadata")
				a.check(t, 0, -1, stateKey, "1:auto")
			}
			a.check(t, 0, -1, "foreign", "late")
		})
	}
}
