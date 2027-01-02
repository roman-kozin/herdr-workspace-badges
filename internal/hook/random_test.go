package hook

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

func (a *testAPI) auto(t *testing.T, w int, panes ...int) badges.Assignment {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	check := func(ts tokens, want badges.Assignment) {
		t.Helper()
		key, value, ok := projection(ts)
		k, v, err := badges.Marker(want.Slot)
		if !ok || err != nil || key != k || value != v {
			t.Fatalf("projection %v does not match %v", ts, want)
		}
	}
	ts := a.ws[w]["tokens"].(tokens)
	got, ok := parseState(ts[stateKey])
	if !ok || got.Mode != badges.Auto || got.Slot > 32 {
		t.Fatalf("expected graphical auto assignment, got %v", ts)
	}
	check(ts, got)
	for _, p := range panes {
		pts := a.ps[p]["tokens"].(tokens)
		if _, present := pts[stateKey]; present {
			t.Fatal("pane has assignment state")
		}
		check(pts, got)
	}
	return got
}

func TestRetirementCleanupFaults(t *testing.T) {
	for _, fault := range []string{"none", "disappeared", "drift", "unknown", "retired workspace disappeared"} {
		t.Run(fault, func(t *testing.T) {
			a := &testAPI{
				ws: []obj{tree(ws("a", 0, nil), "repo", false), tree(ws("b", 1, tokens{stateKey: "1:pinned", "wsb_01": "■"}), "repo", true)},
				ps: []obj{pn("p", "b", "1", tokens{"wsb_01": "■", "foreign": "keep"})},
			}
			if fault == "retired workspace disappeared" {
				delete(a.ps[0]["tokens"].(tokens), "wsb_01")
			}
			if fault != "none" {
				a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
					switch {
					case fault == "drift" && method == "session.snapshot" && a.writes == 1:
						a.ws[0]["tokens"].(tokens)["foreign"] = "late"
					case fault == "retired workspace disappeared" && method == "workspace.report_metadata":
						a.ws, a.ps = a.ws[:1], []obj{}
						return "workspace_not_found", true
					case fault == "disappeared" && method == "pane.report_metadata":
						a.ws[1]["pane_count"], a.ps = 0, []obj{}
						return "pane_not_found", true
					case fault == "unknown" && method == "pane.report_metadata":
						return dropReply{}, true
					}
					return nil, false
				}
			}
			path := a.serve(t)["HERDR_SOCKET_PATH"]
			e, err := localEndpoint(path, os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			ev := event{name: "workspace.created", workspace: &space{ID: "a", Tree: &worktree{Repo: "repo", Linked: new(bool)}}}
			ctx := context.Background()
			err = e.withLockedSnapshot(ctx, false, func(s snapshot) error {
				return e.applyPlan(ctx, &ev, s, func(s snapshot) ([]patch, bool) {
					return planWithChoice(s, &ev, badges.Change{Action: badges.Reconcile}, nil)
				}, false, false)
			})
			if fault == "none" {
				if err != nil {
					t.Fatal(err)
				}
				refreshJournal(t, a, "pane.report_metadata", "workspace.report_metadata", "workspace.report_metadata", "pane.report_metadata")
				a.auto(t, 0, 0)
				a.check(t, 0, 0, "foreign", "keep")
			} else {
				if err == nil || !strings.Contains(err.Error(), "partial or unknown") {
					t.Fatalf("expected incomplete transfer, got %v", err)
				}
				if (fault == "disappeared" || fault == "retired workspace disappeared") && !strings.Contains(err.Error(), "state reread, no rollback") {
					t.Fatalf("expected STOP after valid readback, got %v", err)
				}
				if fault == "retired workspace disappeared" {
					refreshJournal(t, a, "workspace.report_metadata")
					a.check(t, 0, -1, stateKey, "")
					return
				}
				refreshJournal(t, a, "pane.report_metadata")
				a.check(t, 0, -1, stateKey, "")
				a.check(t, 1, -1, stateKey, "1:pinned")
			}
		})
	}
}

func TestUnownedPaneStopsBeforeDraw(t *testing.T) {
	for _, slot := range []int{1, 32, 33} {
		t.Run(fmt.Sprint(slot), func(t *testing.T) {
			key, value, err := badges.Marker(slot)
			if err != nil {
				t.Fatal(err)
			}
			linked := true
			root := space{ID: "root", Tree: &worktree{Repo: "repo", Linked: new(bool)}}
			child := space{ID: "child", Tree: &worktree{Repo: "repo", Linked: &linked}}
			s := snapshot{spaces: map[string]space{"root": root, "child": child},
				panes: map[string]pane{"p": {ID: "p", Workspace: "child", Tokens: tokens{key: value}}}}
			for _, e := range []*event{nil, {name: "workspace.created", workspace: &root}} {
				patches, warn := planWithChoice(s, e, badges.Change{Action: badges.Reconcile}, func(int) int {
					t.Fatal("random selection ran before ownership validation")
					return 0
				})
				if !warn || len(patches) != 0 {
					t.Fatalf("ambiguous projection accepted: %v", patches)
				}
			}
		})
	}
}

func TestPromotionKeepsProof(t *testing.T) {
	linked := true
	root := space{ID: "b", Tree: &worktree{Repo: "repo", Linked: &linked}}
	closed := space{ID: "a", Tree: &worktree{Repo: "repo", Linked: new(bool)}, Tokens: tokens{stateKey: "1:pinned", "wsb_01": "■"}}
	s := snapshot{spaces: map[string]space{"b": root}, panes: map[string]pane{
		"p": {ID: "p", Workspace: "b", Tokens: tokens{"wsb_01": "■"}},
	}}
	e := &event{name: "workspace.closed", closed: &closed}
	patches, warn := plan(s, e)
	if warn || len(patches) != 1 || patches[0].kind != "workspace" || patches[0].cleanup {
		t.Fatalf("same-slot successor lost its evidence: %+v, warning=%t", patches, warn)
	}
	accept(&s, patches[0])
	if next, warn := plan(s, nil); warn || len(next) != 0 {
		t.Fatalf("committed promotion is not stable: %+v, warning=%t", next, warn)
	}
	// Two promoted roots both depend on their old marker; a draw giving
	// the old slot to either cannot erase the other's proof before commit.
	s.spaces["b"] = root
	s.spaces["c"] = space{ID: "c", Tree: root.Tree}
	s.panes["q"] = pane{ID: "q", Workspace: "c", Tokens: tokens{"wsb_01": "■"}}
	if next, warn := plan(s, e); !warn || len(next) != 0 {
		t.Fatalf("mixed promotion must stop: %+v, warning=%t", next, warn)
	}
}

func TestResetTransferPrefixes(t *testing.T) {
	// The deterministic choices are 1 then 10: both old slots change owner.
	fixture := func() snapshot {
		return snapshot{spaces: map[string]space{
			"a": {ID: "a", Tokens: tokens{stateKey: "10:pinned", "wsb_02": "▲"}},
			"b": {ID: "b", Tokens: tokens{stateKey: "1:pinned", "wsb_01": "■"}},
		}, panes: map[string]pane{
			"a": {ID: "a", Workspace: "a", Tokens: tokens{"wsb_02": "▲"}},
			"b": {ID: "b", Workspace: "b", Tokens: tokens{"wsb_01": "■"}},
		}}
	}
	patches, warn := planWithChoice(fixture(), nil, badges.Change{Action: badges.Reset, Confirmed: true}, nil)
	if warn || len(patches) != 6 || !patches[0].cleanup || !patches[1].cleanup {
		t.Fatalf("unexpected transfer plan: %+v, warning=%t", patches, warn)
	}
	for prefix := 0; prefix <= len(patches); prefix++ {
		s := fixture()
		for _, p := range patches[:prefix] {
			accept(&s, p)
		}
		wantA := []string{"▲", "", "", "", "", "■", "■"}[prefix]
		wantB := []string{"■", "■", "", "", "", "", "▲"}[prefix]
		for id, want := range map[string]string{"a": wantA, "b": wantB} {
			_, value, ok := projection(s.panes[id].Tokens)
			if !ok || value != want {
				t.Fatalf("prefix %d pane %s: got %q, want %q", prefix, id, value, want)
			}
		}
		if prefix > 2 {
			// Simulate a move outside the writer lock before a new Refresh.
			p := s.panes["b"]
			delete(s.panes, "b")
			p.ID, p.Workspace = "moved", "a"
			s.panes[p.ID] = p
		}
		before := maps.Clone(s.spaces)
		for repeat := range 2 {
			next, warn := plan(s, nil)
			if warn != (prefix == 3 || prefix == 6) || (warn || repeat == 1) && len(next) != 0 {
				t.Fatalf("prefix %d repeat %d: unexpected plan %v warning=%t", prefix, repeat, next, warn)
			}
			if warn {
				continue
			}
			for _, p := range next {
				accept(&s, p)
			}
			for id, w := range s.spaces {
				if w.Tokens[stateKey] != before[id].Tokens[stateKey] {
					t.Fatalf("prefix %d: Refresh resumed Reset for %s", prefix, id)
				}
			}
		}
	}
}
