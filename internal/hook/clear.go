package hook

import (
	"context"
	"maps"
	"slices"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

// Clear removes visible projections in an already confirmed local session.
// Actions supply their expected parent; CLI discovers its peer separately.
func Clear(ctx context.Context, socket string, peer int, all bool) error {
	return manual(ctx, socket, peer, false, !all, func(s snapshot) ([]patch, bool) { return clearPlan(s, all) })
}

// ClearCLI uses only the explicitly selected socket, without plugin registration.
func ClearCLI(ctx context.Context, socket string, all bool) error {
	return manual(ctx, socket, 0, true, false, func(s snapshot) ([]patch, bool) { return clearPlan(s, all) })
}

func clearPlan(s snapshot, all bool) ([]patch, bool) {
	roots, _ := workspaceRoots(s)
	assignments := make(map[string]badges.Assignment)
	used := make(map[int]bool)
	var visible, service []patch
	project := func(kind, id string, t tokens, a badges.Assignment) bool {
		k, v, ok := projection(t)
		if !ok {
			return false
		}
		if k != "" {
			wantKey, wantValue := marker(a)
			if a.Slot == 0 || k != wantKey || v != wantValue {
				return false
			}
			visible = append(visible, patch{kind: kind, id: id, changes: map[string]*string{k: nil}})
		}
		return true
	}
	for _, id := range slices.Sorted(maps.Keys(s.spaces)) {
		w, root := s.spaces[id], roots[id]
		if root == "" || root != id && hasReserved(w.Tokens) {
			return nil, true
		}
		if raw, present := w.Tokens[stateKey]; present {
			a, ok := parseState(raw)
			if !ok || used[a.Slot] {
				return nil, true
			}
			used[a.Slot], assignments[id] = true, a
			if all {
				service = append(service, patch{kind: "workspace", id: id, changes: map[string]*string{stateKey: nil}})
			}
		}
		if !project("workspace", id, w.Tokens, assignments[id]) {
			return nil, true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(s.panes)) {
		p := s.panes[id]
		if _, present := p.Tokens[stateKey]; present || !project("pane", id, p.Tokens, assignments[roots[p.Workspace]]) {
			return nil, true
		}
	}
	// Keep the evidence for every remaining projection until all visible removals are verified.
	return append(visible, service...), false
}
