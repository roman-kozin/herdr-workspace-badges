package hook

import (
	"maps"
	"slices"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

type patch struct {
	kind, id string
	changes  map[string]*string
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
	return planAssignments(s, e, badges.Change{Action: badges.Reconcile})
}

func planAssignments(s snapshot, e *event, change badges.Change) ([]patch, bool) {
	refresh := e == nil
	changingAssignment := change.Action != badges.Reconcile
	roots, primary := workspaceRoots(s)
	assignments := make(map[string]badges.Assignment)
	input := badges.Snapshot{Session: "validated local endpoint", Complete: true, Workspaces: make(map[string]badges.Workspace)}
	bad := make(map[string]bool)
	slots := make(map[int]string)
	blocked, warning := false, false
	for id, w := range s.spaces {
		k, v, ok := projection(w.Tokens)
		raw, present := w.Tokens[stateKey]
		a, valid := parseState(raw)
		if valid {
			if other := slots[a.Slot]; other != "" {
				bad[id], bad[other], blocked = true, true, true
			}
			slots[a.Slot] = id
		}
		if refresh && (roots[id] == "" || roots[id] != id && hasReserved(w.Tokens)) {
			return nil, true
		}
		if !ok || present && !valid || !present && k != "" {
			bad[id] = true
			blocked = true
			continue
		}
		if present {
			mk, mv := marker(a)
			if k != "" && (k != mk || v != mv) {
				bad[id] = true
				blocked = true
				continue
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
	for _, p := range s.panes {
		if refresh && assignments[roots[p.Workspace]].Slot == 0 && hasReserved(p.Tokens) {
			return nil, true
		}
		if _, present := p.Tokens[stateKey]; present {
			blocked = true
		}
		if roots[p.Workspace] != p.Workspace || assignments[p.Workspace].Slot > 0 || !hasReserved(p.Tokens) {
			continue
		}
		k, v, ok := projection(p.Tokens)
		old := badges.Assignment{}
		if promoted[p.Workspace] {
			old = closedAssignment
		} else if moveCurrent(p) && !bad[roots[e.previousWorkspace]] {
			old = assignments[roots[e.previousWorkspace]]
		}
		mk, mv := marker(old)
		if !ok || old.Slot == 0 || k != mk || v != mv {
			bad[p.Workspace] = true
			blocked = true
		}
	}
	for id, w := range s.spaces {
		if roots[id] == id && assignments[id].Slot == 0 && !bad[id] {
			if (!refresh && !e.newRoot(w) && !promoted[id]) || len(w.Tokens) > maxTokens-2 {
				bad[id] = true
				blocked = true
				continue
			}
			input.Workspaces[id] = badges.Workspace{State: badges.NewRoot}
		}
	}
	result := make(map[string]badges.Assignment)
	if !blocked {
		var err error
		result, err = badges.Apply(input, input, change)
		if err != nil {
			return nil, true
		}
	} else {
		// Unknown occupancy blocks allocation/retirement, not safe repairs of
		// independently consistent live assignments.
		for id, a := range assignments {
			if roots[id] == id && !bad[id] {
				result[id] = a
			}
		}
	}
	var retire, spaces, panes []patch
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
			*list = append(*list, patch{kind, id, changes})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.spaces)) {
		w := s.spaces[id]
		root := roots[id]
		if bad[id] {
			continue
		}
		if root == id {
			if a := result[id]; a.Slot > 0 {
				k, v := marker(a)
				add(&spaces, "workspace", id, w.Tokens, tokens{stateKey: formatState(a), k: v})
			}
		} else if !blocked && assignments[id].Slot > 0 {
			add(&retire, "workspace", id, w.Tokens, nil)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.panes)) {
		p := s.panes[id]
		root := roots[p.Workspace]
		w := s.spaces[p.Workspace]
		if bad[p.Workspace] || (root != "" && result[root].Slot == 0) {
			warning = true
			continue
		}
		k, v, ok := projection(p.Tokens)
		if _, state := p.Tokens[stateKey]; !ok || state {
			warning = true
			continue
		}
		want := make(tokens)
		if a := result[root]; a.Slot > 0 {
			key, value := marker(a)
			want[key] = value
		}
		matched := k == "" || want[k] == v && len(want) != 0 && v != ""
		matches := func(a badges.Assignment) bool { mk, mv := marker(a); return a.Slot > 0 && mk == k && mv == v }
		if changingAssignment {
			// A desired marker is not evidence that an existing marker is ours.
			matched = k == "" || matches(assignments[root])
		}
		if !matched && !blocked && root != p.Workspace {
			matched = matches(assignments[p.Workspace])
		}
		if !matched && closedSource(w) {
			matched = matches(closedAssignment)
		}
		if !matched && root == "" {
			for _, parent := range primary[w.Tree.Repo] {
				if matches(result[parent]) {
					matched = true
					break
				}
			}
		}
		if !matched && moveCurrent(p) {
			matched = matches(result[roots[e.previousWorkspace]])
		}
		if root == "" {
			warning = true
		}
		if !matched {
			warning = true
			continue
		}
		add(&panes, "pane", id, p.Tokens, want)
	}
	return append(append(retire, spaces...), panes...), blocked || warning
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
