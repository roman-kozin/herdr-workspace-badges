package hook

import (
	"maps"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

func TestPlanSwapNumericSlotAndUnmarkedLinkedPane(t *testing.T) {
	primary, linked := false, true
	s := snapshot{
		spaces: map[string]space{
			"a":     {ID: "a", Tree: &worktree{Repo: "repo", Linked: &primary}, Tokens: tokens{stateKey: "1:pinned", "wsb_01": "■", "foreign": "root"}},
			"b":     {ID: "b", Tokens: tokens{stateKey: "33:auto", "wsb_01": "33"}},
			"child": {ID: "child", Tree: &worktree{Repo: "repo", Linked: &linked}},
		},
		panes: map[string]pane{
			"pc": {ID: "pc", Workspace: "child", Tokens: tokens{"foreign": "pane"}},
		},
	}
	change := badges.Change{Action: badges.Swap, Target: "a", Slot: 33, Confirmed: true}
	original := s.panes["pc"]
	unexpected := original
	unexpected.Tokens = tokens{"wsb_01": "33", "foreign": "pane"}
	s.panes["pc"] = unexpected
	if _, warn := planAssignments(s, nil, change); !warn {
		t.Fatal("the desired projection does not prove ownership of the old one")
	}
	s.panes["pc"] = original
	patches, warn := planAssignments(s, nil, change)
	if warn || len(patches) != 3 {
		t.Fatalf("expected two roots and one linked pane, got %v (warning %t)", patches, warn)
	}
	for _, p := range patches {
		if _, touched := p.changes["foreign"]; touched {
			t.Fatalf("patch touched a foreign token: %+v", p)
		}
		accept(&s, p)
	}
	if !maps.Equal(s.spaces["a"].Tokens, tokens{stateKey: "33:pinned", "wsb_01": "33", "foreign": "root"}) ||
		!maps.Equal(s.spaces["b"].Tokens, tokens{stateKey: "1:auto", "wsb_01": "■"}) ||
		len(s.spaces["child"].Tokens) != 0 || !maps.Equal(s.panes["pc"].Tokens, tokens{"wsb_01": "33", "foreign": "pane"}) {
		t.Fatalf("unexpected projected swap: %+v / %+v", s.spaces, s.panes)
	}
}
