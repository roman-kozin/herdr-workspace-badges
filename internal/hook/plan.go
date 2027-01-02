package hook

import (
	"maps"
	"math/rand/v2"
	"slices"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

type patch struct {
	kind, id string
	changes  map[string]*string
	cleanup  bool
	transfer bool // Set on the first patch of a slot-transfer plan.
}

func workspaceRoots(s snapshot) (roots map[string]string, primary map[string][]string) {
	primary = make(map[string][]string)
	for id, w := range s.spaces {
		if w.Tree != nil && !w.Tree.linked() {
			primary[w.Tree.Repo] = append(primary[w.Tree.Repo], id)
		}
	}
	roots = make(map[string]string)
	for id, w := range s.spaces {
		roots[id] = id
		if w.Tree.linked() {
			switch group := primary[w.Tree.Repo]; len(group) {
			case 1:
				roots[id] = group[0]
			case 0:
			default:
				roots[id] = ""
			}
		}
	}
	return roots, primary
}

// A nil event selects manual Refresh: no event-derived ownership or transitions.
func plan(s snapshot, e *event) ([]patch, bool) {
	return planWithChoice(s, e, badges.Change{Action: badges.Reconcile}, nil)
}

func planAssignments(s snapshot, e *event, change badges.Change) ([]patch, bool) {
	return planWithChoice(s, e, change, rand.IntN)
}

func planWithChoice(s snapshot, e *event, change badges.Change, choose func(int) int, loaders ...allocationLoader) ([]patch, bool) {
	refresh := e == nil
	roots, _ := workspaceRoots(s)
	assignments := make(map[string]badges.Assignment)
	input := badges.Snapshot{Session: "validated local endpoint", Complete: true, Workspaces: make(map[string]badges.Workspace)}
	slots := make(map[int]string)
	warning := false
	for id, w := range s.spaces {
		k, v, ok := projection(w.Tokens)
		raw, present := w.Tokens[stateKey]
		a, valid := parseState(raw)
		if valid {
			if slots[a.Slot] != "" {
				return nil, true
			}
			slots[a.Slot] = id
		}
		if roots[id] == "" || refresh && roots[id] != id && hasReserved(w.Tokens) {
			return nil, true
		}
		if !ok || present && !valid || !present && k != "" {
			return nil, true
		}
		if present {
			mk, mv := marker(a)
			if k != "" && (k != mk || v != mv) || roots[id] == id && k == "" && len(w.Tokens) >= maxTokens {
				return nil, true
			}
			assignments[id] = a
			state := badges.AssignedRoot
			if roots[id] != id {
				state = badges.Retired
			}
			input.Workspaces[id] = badges.Workspace{State: state, Assignment: a}
		} else if roots[id] != id {
			input.Workspaces[id] = badges.Workspace{State: badges.NonRoot}
		}
	}
	// An old primary's exact projection on a surviving linked pane can support
	// promotion on a confirmed close. A blank standalone is not evidence.
	var closedAssignment badges.Assignment
	if e != nil && e.closed != nil && e.closed.Tree != nil && !e.closed.Tree.linked() && s.spaces[e.closed.ID].ID == "" {
		w := e.closed
		a, ok := parseState(w.Tokens[stateKey])
		k, v, valid := projection(w.Tokens)
		mk, mv := marker(a)
		if ok && valid && (k == "" || k == mk && v == mv) && slots[a.Slot] == "" {
			closedAssignment = a
		}
	}
	promoted := make(map[string]bool)
	if closedAssignment.Slot > 0 {
		k, v := marker(closedAssignment)
		for _, p := range s.panes {
			w := s.spaces[p.Workspace]
			if w.Tree.linked() && roots[w.ID] == w.ID && w.Tree.Repo == e.closed.Tree.Repo && len(p.Tokens) > 0 {
				pk, pv, ok := projection(p.Tokens)
				if ok && pk == k && pv == v {
					promoted[w.ID] = true
				}
			}
		}
	}
	moveCurrent := func(p pane) bool {
		return e != nil && e.moved != nil && e.moved.ID == p.ID && e.moved.Terminal == p.Terminal && e.moved.Workspace == p.Workspace && e.moved.Tab == p.Tab && s.panes[e.previousPane].ID == ""
	}
	closedSource := func(w space) bool {
		return closedAssignment.Slot > 0 && w.Tree.linked() && w.Tree.Repo == e.closed.Tree.Repo
	}
	paneSlots := make(map[string]int)
	for _, p := range s.panes {
		if refresh && assignments[roots[p.Workspace]].Slot == 0 && hasReserved(p.Tokens) {
			return nil, true
		}
		if _, present := p.Tokens[stateKey]; present {
			return nil, true
		}
		k, v, ok := projection(p.Tokens)
		if !ok || k == "" && len(p.Tokens) >= maxTokens {
			return nil, true
		}
		if k == "" {
			continue
		}
		root := roots[p.Workspace]
		old := []badges.Assignment{assignments[root], assignments[p.Workspace]}
		if closedSource(s.spaces[p.Workspace]) {
			old = append(old, closedAssignment)
		}
		if moveCurrent(p) {
			old = append(old, assignments[roots[e.previousWorkspace]])
		}
		for _, a := range old {
			mk, mv := marker(a)
			if a.Slot > 0 && k == mk && v == mv {
				paneSlots[p.ID] = a.Slot
				break
			}
		}
		if paneSlots[p.ID] == 0 {
			return nil, true
		}
	}
	needsAllocation := change.Action == badges.Reset
	for id, w := range s.spaces {
		if roots[id] == id && assignments[id].Slot == 0 {
			if (!refresh && !e.newRoot(w) && !promoted[id]) || len(w.Tokens) > maxTokens-2 {
				return nil, true
			}
			input.Workspaces[id] = badges.Workspace{State: badges.NewRoot}
			needsAllocation = needsAllocation || change.Action == badges.Reconcile
		}
	}
	sequential := false
	if needsAllocation && len(loaders) != 0 && loaders[0] != nil {
		var err error
		sequential, err = loaders[0]()
		if err != nil {
			return nil, true
		}
	}
	result, err := badges.ApplyWithPolicy(input, input, change, choose, sequential)
	if err != nil {
		return nil, true
	}
	transfers := make(map[int]string)
	if change.Action == badges.Reset || change.Action == badges.Reconcile {
		for id, a := range result {
			old := slots[a.Slot]
			if old != "" && old != id || a.Slot == closedAssignment.Slot {
				transfers[a.Slot] = id
			}
		}
	}
	var cleanup, retire, spaces, panes []patch
	add := func(list *[]patch, kind, id string, t tokens, want tokens) {
		changes := make(map[string]*string)
		size := len(t)
		for k := range t {
			if _, ok := want[k]; stringsReserved(k) && !ok {
				changes[k] = nil
				size--
			}
		}
		for k, v := range want {
			if old, ok := t[k]; !ok || old != v {
				changes[k] = &v
				if !ok {
					size++
				}
			}
		}
		if size > maxTokens || len(changes) > 16 {
			warning = true
			return
		}
		if len(changes) > 0 {
			*list = append(*list, patch{kind: kind, id: id, changes: changes})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.spaces)) {
		w := s.spaces[id]
		root := roots[id]
		if root == id {
			if a := result[id]; a.Slot > 0 {
				k, v := marker(a)
				add(&spaces, "workspace", id, w.Tokens, tokens{stateKey: formatState(a), k: v})
			}
		} else if assignments[id].Slot > 0 {
			add(&retire, "workspace", id, w.Tokens, nil)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.panes)) {
		p := s.panes[id]
		root := roots[p.Workspace]
		old := paneSlots[id]
		if recipient := transfers[old]; recipient != "" {
			// A successor can retain its own promotion evidence, but must not
			// erase another successor's evidence before that root is committed.
			promotionEvidence := old == closedAssignment.Slot && promoted[p.Workspace] && assignments[p.Workspace].Slot == 0
			if promotionEvidence && root != recipient {
				return nil, true
			}
			if !promotionEvidence {
				key, _, _ := badges.Marker(old)
				cleanup = append(cleanup, patch{kind: "pane", id: id, changes: map[string]*string{key: nil}, cleanup: true})
				p.Tokens = maps.Clone(p.Tokens)
				delete(p.Tokens, key)
			}
		}
		want := make(tokens)
		if a := result[root]; a.Slot > 0 {
			key, value := marker(a)
			want[key] = value
		}
		add(&panes, "pane", id, p.Tokens, want)
	}
	if warning {
		return nil, true
	}
	patches := append(append(append(cleanup, retire...), spaces...), panes...)
	if len(patches) != 0 && len(transfers) != 0 {
		patches[0].transfer = true
	}
	return patches, false
}

func creationTarget(s snapshot, e event) bool {
	if e.created == nil {
		return false
	}
	p := s.panes[e.created.ID]
	return p.ID == e.created.ID && p.Workspace == e.created.Workspace &&
		p.Tab == e.created.Tab && p.Terminal == e.created.Terminal
}

func pendingCreation(s snapshot, e event) space {
	if !creationTarget(s, e) || hasReserved(e.created.Tokens) {
		return space{}
	}
	w := s.spaces[e.created.Workspace]
	if w.Tree.linked() || hasReserved(w.Tokens) || len(w.Tokens) > maxTokens-2 {
		return space{}
	}
	// Exclude only the clean target and its panes. Any other unresolved
	// state or pending repair keeps the original reconciliation path.
	other := snapshot{spaces: maps.Clone(s.spaces), panes: maps.Clone(s.panes), tabs: s.tabs}
	delete(other.spaces, w.ID)
	for _, sibling := range other.spaces {
		if w.Tree != nil && sibling.Tree.linked() && sibling.Tree.Repo == w.Tree.Repo {
			return space{}
		}
	}
	for id, p := range s.panes {
		if p.Workspace == w.ID {
			if hasReserved(p.Tokens) || len(p.Tokens) >= maxTokens {
				return space{}
			}
			delete(other.panes, id)
		}
	}
	if patches, warn := plan(other, &e); warn || len(patches) != 0 {
		return space{}
	}
	return w
}

func stringsReserved(k string) bool { return len(k) >= 4 && k[:4] == "wsb_" }
