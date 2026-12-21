package hook

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

// Issue identifies an object by its one-based ordinal in the sorted snapshot,
// never by a name or a wire identifier.
type Issue struct {
	Kind, Key, Cause string
	Object           int
}

// Inspect reads one validated snapshot without joining writer coordination.
func Inspect(ctx context.Context, socket string, peer int, discover bool) ([]Issue, string) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if discover {
		peer = os.Getpid()
	}
	e, err := localEndpoint(socket, peer)
	if err != nil {
		return nil, "endpoint"
	}
	if discover {
		conn, err := e.connect(ctx, true)
		if err != nil {
			return nil, "endpoint"
		}
		conn.Close()
	}
	s, err := e.snapshot(ctx)
	var mismatch protocolMismatch
	switch {
	case errors.As(err, &mismatch):
		return nil, mismatch.Error()
	case errors.Is(err, errEndpoint):
		return nil, "endpoint"
	case err != nil:
		return nil, "snapshot"
	}
	return inspectSnapshot(s), ""
}

func inspectSnapshot(s snapshot) []Issue {
	roots, _ := workspaceRoots(s)
	assignments := make(map[string]badges.Assignment)
	slots := make(map[int]int)
	traces := make(map[string]bool)
	for id, w := range s.spaces {
		if a, ok := parseState(w.Tokens[stateKey]); ok {
			assignments[id] = a
			slots[a.Slot]++
		}
		if hasReserved(w.Tokens) {
			traces[roots[id]] = true
		}
	}
	for _, p := range s.panes {
		if hasReserved(p.Tokens) {
			traces[roots[p.Workspace]] = true
		}
	}
	var out []Issue
	check := func(kind string, n int, t tokens, a badges.Assignment, expected bool, needed int) {
		add := func(key, cause string) { out = append(out, Issue{kind, key, cause, n}) }
		k, value, ok := projection(t)
		mk, mv := marker(a)
		switch {
		case !ok:
			add("wsb_", "invalid_marker_set")
		case k != "" && !expected:
			add("$"+k, "residual_marker")
		case k != "" && (k != mk || value != mv):
			add("$"+k, "conflicting_marker")
		case k == "" && expected && a.Slot != 0:
			add("$"+mk, "missing_marker")
			needed++
		}
		if len(t)+needed > maxTokens {
			add("wsb_", "capacity")
		}
	}
	for i, id := range slices.Sorted(maps.Keys(s.spaces)) {
		w, a, root := s.spaces[id], assignments[id], roots[id]
		add := func(key, cause string) { out = append(out, Issue{"Workspace", key, cause, i + 1}) }
		_, present := w.Tokens[stateKey]
		if present && a.Slot == 0 {
			add(stateKey, "invalid_state")
		}
		if a.Slot != 0 && slots[a.Slot] > 1 {
			add(stateKey, "duplicate_slot")
		}
		if root == "" {
			add("wsb_", "ambiguous_worktree")
		}
		if root != id && present {
			add(stateKey, "residual_state")
		}
		needed := 0
		if root == id && !present {
			if traces[id] {
				add(stateKey, "lost_state")
			} else {
				add(stateKey, "empty_root")
				needed = 2
			}
		}
		check("Workspace", i+1, w.Tokens, a, root == id && a.Slot != 0, needed)
	}
	for i, id := range slices.Sorted(maps.Keys(s.panes)) {
		p := s.panes[id]
		root := roots[p.Workspace]
		if _, ok := p.Tokens[stateKey]; ok {
			out = append(out, Issue{"Pane", stateKey, "residual_state", i + 1})
		}
		a := assignments[root]
		needed := 0
		if root != "" && !traces[root] {
			needed = 1
		}
		check("Pane", i+1, p.Tokens, a, root != "" && a.Slot != 0, needed)
	}
	return out
}
