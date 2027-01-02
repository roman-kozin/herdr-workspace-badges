// Package badges computes assignments from trusted, typed snapshots. It does not
// identify servers, infer roles or ownership, or publish metadata.
package badges

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
)

type Mode uint8

const (
	Auto Mode = iota + 1
	Pinned
)

type Assignment struct {
	Slot int
	Mode Mode
}

type State uint8

const (
	// NewRoot requires affirmative evidence, not just missing metadata.
	NewRoot State = iota + 1
	AssignedRoot
	// Retired confirms closing or demotion of a previously assigned root.
	Retired
	NonRoot
)

type Workspace struct {
	State      State
	Assignment Assignment
}

// Snapshot is an immutable input for one verified server incarnation. Complete
// means all relevant roots and retirements are accounted for. The caller must
// reject or mark untrusted metadata/roles as unresolved, not normalize them
// into a valid Workspace. Session is opaque evidence supplied by the caller,
// not an identity derived here from a socket path or Workspace ID.
type Snapshot struct {
	Session    string
	Complete   bool
	Workspaces map[string]Workspace
}

type Action uint8

const (
	Reconcile Action = iota + 1
	Pin
	Unpin
	Swap
	Reset
)

type Change struct {
	Action    Action
	Target    string
	Slot      int
	Confirmed bool
}

// Apply compares the approved context with the latest snapshot. It returns a
// fresh map of all live root assignments on success, or nil on refusal. This
// comparison is not CAS; publishing the result is outside this package.
func Apply(expected, current Snapshot, change Change) (map[string]Assignment, error) {
	return ApplyWithChoice(expected, current, change, rand.IntN)
}

// ApplyWithChoice uses a deterministic representative when choose is nil.
func ApplyWithChoice(expected, current Snapshot, change Change, choose func(int) int) (map[string]Assignment, error) {
	return ApplyWithPolicy(expected, current, change, choose, false)
}

// ApplyWithPolicy optionally assigns the lowest free positive slot.
func ApplyWithPolicy(expected, current Snapshot, change Change, choose func(int) int, sequential bool) (map[string]Assignment, error) {
	if !expected.Complete || !current.Complete || current.Session == "" {
		return nil, fmt.Errorf("unverified or incomplete snapshot")
	}
	if expected.Session != current.Session || !maps.Equal(expected.Workspaces, current.Workspaces) {
		return nil, fmt.Errorf("stale snapshot")
	}
	ids := slices.Sorted(maps.Keys(current.Workspaces))
	used := make(map[int]string)
	result := make(map[string]Assignment)
	var pending []string
	for _, id := range ids {
		w := current.Workspaces[id]
		if id == "" {
			return nil, fmt.Errorf("empty Workspace ID")
		}
		switch w.State {
		case AssignedRoot, Retired:
			a := w.Assignment
			if a.Slot <= 0 || (a.Mode != Auto && a.Mode != Pinned) {
				return nil, fmt.Errorf("invalid or missing assignment for %q", id)
			}
			if other, ok := used[a.Slot]; ok {
				return nil, fmt.Errorf("duplicate slot %d for %q and %q", a.Slot, other, id)
			}
			used[a.Slot] = id
			if w.State == AssignedRoot {
				result[id] = a
			}
		case NewRoot, NonRoot:
			if w.Assignment != (Assignment{}) {
				return nil, fmt.Errorf("unexpected assignment for %q", id)
			}
			if w.State == NewRoot {
				pending = append(pending, id)
			}
		default:
			return nil, fmt.Errorf("unresolved workspace %q", id)
		}
	}
	for _, id := range ids {
		if w := current.Workspaces[id]; w.State == Retired {
			delete(used, w.Assignment.Slot)
		}
	}
	switch change.Action {
	case Reconcile, Reset:
		if change.Target != "" || change.Slot != 0 {
			return nil, fmt.Errorf("unexpected target or slot")
		}
		if change.Action == Reset {
			if !change.Confirmed {
				return nil, fmt.Errorf("reset requires confirmation")
			}
			clear(used)
			clear(result)
			pending = pending[:0]
			for _, id := range ids {
				if w := current.Workspaces[id]; w.State == AssignedRoot || w.State == NewRoot {
					pending = append(pending, id)
				}
			}
		}
		slot, full := 33, sequential
		if sequential {
			slot = 1
		}
		for _, id := range pending {
			selected := 0
			if !full {
				selected = graphical(used, choose)
				full = selected == 0
			}
			if full {
				for used[slot] != "" {
					if slot == math.MaxInt {
						return nil, fmt.Errorf("slot space exhausted")
					}
					slot++
				}
				selected = slot
			}
			used[selected] = id
			result[id] = Assignment{Slot: selected, Mode: Auto}
		}
	case Pin, Unpin, Swap:
		if len(pending) != 0 {
			return nil, fmt.Errorf("reconcile new roots before changing pins")
		}
		target, ok := result[change.Target]
		if !ok {
			return nil, fmt.Errorf("target does not have a live assignment")
		}
		owner := used[change.Slot]
		switch change.Action {
		case Pin:
			if change.Slot <= 0 || (owner != "" && owner != change.Target) {
				return nil, fmt.Errorf("slot is not current or free")
			}
			target = Assignment{Slot: change.Slot, Mode: Pinned}
		case Unpin:
			if change.Slot != 0 {
				return nil, fmt.Errorf("unpin does not take a slot")
			}
			target.Mode = Auto
		case Swap:
			if !change.Confirmed || owner == "" || owner == change.Target || result[owner].Mode != Auto {
				return nil, fmt.Errorf("swap requires confirmation and another root's auto slot")
			}
			result[owner] = Assignment{Slot: target.Slot, Mode: Auto}
			target = Assignment{Slot: change.Slot, Mode: Pinned}
		}
		result[change.Target] = target
	default:
		return nil, fmt.Errorf("unknown action")
	}
	return result, nil
}

func graphical(used map[int]string, choose func(int) int) int {
	var colors [8]int
	var shapes [4]int
	for slot := range used {
		colors[(slot-1)%8]++
		if slot <= 32 {
			shapes[(slot-1)/8]++
		}
	}
	var candidates [32]int
	n, bestColor, bestShape := 0, math.MaxInt, math.MaxInt
	for slot := 1; slot <= 32; slot++ {
		c, sh := colors[(slot-1)%8], shapes[(slot-1)/8]
		if used[slot] != "" || c > bestColor || c == bestColor && sh > bestShape {
			continue
		}
		if c < bestColor || sh < bestShape {
			n, bestColor, bestShape = 0, c, sh
		}
		candidates[n] = slot
		n++
	}
	if n > 1 && choose != nil {
		return candidates[choose(n)]
	}
	return candidates[0]
}

func Marker(slot int) (key, value string, err error) {
	if slot <= 0 {
		return "", "", fmt.Errorf("slot must be positive")
	}
	key = fmt.Sprintf("wsb_%02d", (slot-1)%8+1)
	if slot > 32 {
		return key, strconv.Itoa(slot), nil
	}
	return key, [...]string{"■", "▲", "◆", "▮"}[(slot-1)/8], nil
}
