package hook

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
	"github.com/roman-kozin/herdr-workspace-badges/internal/popup"
)

// PopupTarget names the original surface, which can belong to a linked Space.
type PopupTarget struct{ Workspace, Tab, Pane string }

// PopupBinding is the untrusted handoff from the Action. Socket is the original
// verified physical path; Root is the resolved assignment owner at invocation.
type PopupBinding struct {
	Socket     string
	Dev, Inode uint64
	Peer       int
	Target     PopupTarget
	Root       string
	TargetRole string
	RootRole   string
	Setup      bool   `json:",omitempty"`
	Config     string `json:",omitempty"`
}

// PopupSession owns the read set shown to the user. It holds no writer lock
// while the caller runs the picker. Use it once and do not copy it.
type PopupSession struct {
	endpoint endpoint
	binding  PopupBinding
	expected snapshot
	used     atomic.Bool
}

func (b PopupBinding) matches(s snapshot) bool {
	t := b.Target
	p := s.panes[t.Pane]
	if s.focus != t || p.ID != t.Pane || p.Workspace != t.Workspace || p.Tab != t.Tab || s.tabs[t.Tab].Workspace != t.Workspace {
		return false
	}
	roots, _ := workspaceRoots(s)
	return roots[t.Workspace] == b.Root && roots[b.Root] == b.Root &&
		popupRole(s.spaces[t.Workspace]) == b.TargetRole && popupRole(s.spaces[b.Root]) == b.RootRole
}

func popupRole(w space) string {
	switch {
	case w.ID == "":
		return ""
	case w.Tree == nil:
		return "standalone"
	case w.Tree.linked():
		return "linked"
	default:
		return "primary"
	}
}

// OpenPopup checks the original claims against the independent popup context,
// the server-injected socket path and a fresh snapshot. It never learns a new peer.
func OpenPopup(ctx context.Context, socket string, b PopupBinding, opened PopupTarget) (*PopupSession, popup.View, error) {
	for _, id := range []string{b.Target.Workspace, b.Target.Tab, b.Target.Pane, b.Root} {
		if !popupID(id) {
			return nil, popup.View{}, errStale
		}
	}
	if opened != b.Target {
		return nil, popup.View{}, errStale
	}
	if socket != b.Socket {
		return nil, popup.View{}, errEndpoint
	}
	e, err := localEndpoint(socket, b.Peer)
	if err != nil {
		return nil, popup.View{}, err
	}
	stat := e.inode.Sys().(*syscall.Stat_t)
	if uint64(stat.Dev) != b.Dev || uint64(stat.Ino) != b.Inode {
		return nil, popup.View{}, errEndpoint
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	s, err := e.snapshot(ctx)
	if err != nil {
		return nil, popup.View{}, err
	}
	if !b.matches(s) {
		return nil, popup.View{}, errStale
	}
	if _, warn := plan(s, nil); warn {
		return nil, popup.View{}, errUnresolved
	}
	roots, _ := workspaceRoots(s)
	view := popup.View{Target: b.Root, Session: socket, Snapshot: badges.Snapshot{Session: socket, Complete: true, Workspaces: make(map[string]badges.Workspace, len(roots))}}
	view.Labels = make(map[string]string)
	for id, root := range roots {
		var label string
		if json.Unmarshal(s.spaces[id].Label, &label) == nil && label != "" {
			view.Labels[id] = label
		}
		w := badges.Workspace{State: badges.NonRoot}
		if id == root {
			w.State = badges.NewRoot
			if a, ok := parseState(s.spaces[id].Tokens[stateKey]); ok {
				w.State = badges.AssignedRoot
				w.Assignment = a
			}
		}
		view.Snapshot.Workspaces[id] = w
	}
	return &PopupSession{endpoint: e, binding: b, expected: s}, view, nil
}

// Apply consumes the choice once. A zero Change is cancellation and performs
// no RPC. Otherwise a fresh writer budget starts after the choice is complete.
func (p *PopupSession) Apply(ctx context.Context, change badges.Change, approved ...bool) (bool, error) {
	if p == nil || p.used.Swap(true) {
		return false, errStale
	}
	if change == (badges.Change{}) {
		return false, nil
	}
	switch change.Action {
	case badges.Pin, badges.Unpin, badges.Swap:
		if change.Target != p.binding.Root {
			return false, errStale
		}
	case badges.Reset:
	default:
		return false, errUnresolved
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	e := &p.endpoint
	if err := e.check(); err != nil {
		return false, err
	}
	changed := false
	err := e.withLockedSnapshot(ctx, false, func(s snapshot) error {
		if !p.binding.matches(s) || !equal(p.expected, s) {
			return errStale
		}
		var load allocationLoader
		if change.Action == badges.Reset && e.allocation != nil {
			mode, err := e.allocation()
			if err != nil {
				return err
			}
			if len(approved) != 1 || mode != approved[0] {
				return errStale
			}
			load = func() (bool, error) { return mode, nil }
		}
		return e.applyPlan(ctx, nil, s, func(s snapshot) ([]patch, bool) {
			patches, warn := planWithChoice(s, nil, change, rand.IntN, load)
			changed = len(patches) != 0
			return patches, warn
		}, change.Action == badges.Reset, true)
	})
	return changed && err == nil, err
}
