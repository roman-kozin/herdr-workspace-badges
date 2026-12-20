package hook

import (
	"fmt"
	"slices"
	"testing"
)

func TestInspectSnapshot(t *testing.T) {
	yes, no := true, false
	full := tokens{}
	for i := 0; i < 32; i++ {
		full[fmt.Sprint(i)] = "private"
	}
	s := snapshot{spaces: map[string]space{
		"a": {Tokens: tokens{stateKey: "1:pinned"}},
		"b": {Tree: &worktree{Repo: "private", Linked: &no}, Tokens: tokens{stateKey: "2:auto", "wsb_02": "■"}},
		"c": {Tree: &worktree{Repo: "private", Linked: &no}, Tokens: tokens{stateKey: "2:auto", "wsb_03": "private"}},
		"d": {Tree: &worktree{Repo: "private", Linked: &yes}},
		"e": {Tokens: tokens{"wsb_08": "private"}},
		"f": {Tokens: full},
		"g": {Tokens: tokens{stateKey: "broken", "wsb_unknown": "private"}},
	}, panes: map[string]pane{
		"1": {Workspace: "a"}, "2": {Workspace: "d", Tokens: tokens{"wsb_02": "■"}}, "3": {Workspace: "f", Tokens: full},
	}}
	got := inspectSnapshot(s)
	for _, want := range []Issue{
		{"Workspace", "$wsb_01", "missing_marker", 1}, {"Pane", "$wsb_01", "missing_marker", 1},
		{"Workspace", stateKey, "duplicate_slot", 2}, {"Workspace", stateKey, "duplicate_slot", 3},
		{"Workspace", "$wsb_03", "conflicting_marker", 3}, {"Workspace", "wsb_", "ambiguous_worktree", 4},
		{"Pane", "$wsb_02", "residual_marker", 2}, {"Workspace", stateKey, "lost_state", 5},
		{"Workspace", stateKey, "empty_root", 6}, {"Workspace", "wsb_", "capacity", 6}, {"Pane", "wsb_", "capacity", 3},
		{"Workspace", stateKey, "invalid_state", 7}, {"Workspace", "wsb_", "invalid_marker_set", 7},
	} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %+v in %+v", want, got)
		}
	}
}
