package hook

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"strconv"
	"strings"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

const stateKey = "wsb_state"
const maxTokens = 32
const snapshotProtocol = 22

const versionNumber = `(0|[1-9][0-9]*)`
const prereleaseID = `(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)`

var releaseVersion = regexp.MustCompile(`^` + versionNumber + `\.` + versionNumber + `\.` + versionNumber +
	`(-` + prereleaseID + `(\.` + prereleaseID + `)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

type tokens map[string]string

func (t *tokens) UnmarshalJSON(b []byte) error {
	var raw map[string]*string
	if json.Unmarshal(b, &raw) != nil || raw == nil || len(raw) > maxTokens {
		return errWire
	}
	*t = make(tokens, len(raw))
	for k, v := range raw {
		if k == "" || v == nil {
			return errWire
		}
		(*t)[k] = *v
	}
	return nil
}

type worktree struct {
	Repo   string `json:"repo_key"`
	Linked *bool  `json:"is_linked_worktree"`
}

func (w *worktree) valid() bool  { return w == nil || w.Repo != "" && w.Linked != nil }
func (w *worktree) linked() bool { return w != nil && w.Linked != nil && *w.Linked }
func sameTree(a, b *worktree) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Repo == b.Repo && a.linked() == b.linked()
}

type space struct {
	Label  json.RawMessage `json:"label"` // Optional display-only data; never compared or sent.
	ID     string          `json:"workspace_id"`
	Count  *int            `json:"pane_count"`
	Tree   *worktree       `json:"worktree"`
	Tokens tokens
}
type pane struct {
	ID        string `json:"pane_id"`
	Workspace string `json:"workspace_id"`
	Terminal  string `json:"terminal_id"`
	Tab       string `json:"tab_id"`
	Tokens    tokens
}
type tab struct {
	ID        string `json:"tab_id"`
	Workspace string `json:"workspace_id"`
}
type snapshot struct {
	version string
	spaces  map[string]space
	panes   map[string]pane
	tabs    map[string]tab
	focus   PopupTarget
}

func (e *endpoint) snapshot(ctx context.Context) (snapshot, error) {
	var reply struct {
		Type     string
		Snapshot struct {
			Version          string
			Protocol         int
			Workspaces       []space
			Panes            []pane
			Tabs             []tab
			FocusedWorkspace string `json:"focused_workspace_id"`
			FocusedTab       string `json:"focused_tab_id"`
			FocusedPane      string `json:"focused_pane_id"`
		}
	}
	if err := e.rpc(ctx, "session.snapshot", struct{}{}, &reply); err != nil {
		return snapshot{}, err
	}
	r := reply.Snapshot
	if reply.Type != "session_snapshot" || !releaseVersion.MatchString(r.Version) || r.Protocol <= 0 || r.Workspaces == nil || r.Panes == nil || r.Tabs == nil {
		return snapshot{}, errWire
	}
	s := snapshot{
		version: r.Version,
		spaces:  make(map[string]space), panes: make(map[string]pane), tabs: make(map[string]tab),
		focus: PopupTarget{r.FocusedWorkspace, r.FocusedTab, r.FocusedPane},
	}
	for _, w := range r.Workspaces {
		if w.ID == "" || s.spaces[w.ID].ID != "" || w.Count == nil || !w.Tree.valid() {
			return snapshot{}, errWire
		}
		s.spaces[w.ID] = w
	}
	for _, t := range r.Tabs {
		if t.ID == "" || s.tabs[t.ID].ID != "" || s.spaces[t.Workspace].ID == "" {
			return snapshot{}, errWire
		}
		s.tabs[t.ID] = t
	}
	counts := make(map[string]int)
	terminals := make(map[string]bool)
	for _, p := range r.Panes {
		if p.ID == "" || p.Terminal == "" || terminals[p.Terminal] || p.Tab == "" || s.tabs[p.Tab].Workspace != p.Workspace || s.spaces[p.Workspace].ID == "" || s.panes[p.ID].ID != "" {
			return snapshot{}, errWire
		}
		terminals[p.Terminal] = true
		counts[p.Workspace]++
		s.panes[p.ID] = p
	}
	for id, w := range s.spaces {
		if counts[id] != *w.Count {
			return snapshot{}, errWire
		}
	}
	if r.Protocol != snapshotProtocol {
		return snapshot{}, protocolMismatch{actual: r.Protocol}
	}
	return s, nil
}

func parseState(value string) (badges.Assignment, bool) {
	slot, mode, ok := strings.Cut(value, ":")
	n, err := strconv.Atoi(slot)
	if !ok || err != nil || n < 1 || strconv.Itoa(n) != slot {
		return badges.Assignment{}, false
	}
	switch mode {
	case "auto":
		return badges.Assignment{Slot: n, Mode: badges.Auto}, true
	case "pinned":
		return badges.Assignment{Slot: n, Mode: badges.Pinned}, true
	}
	return badges.Assignment{}, false
}

func formatState(a badges.Assignment) string {
	if a.Mode == badges.Pinned {
		return strconv.Itoa(a.Slot) + ":pinned"
	}
	return strconv.Itoa(a.Slot) + ":auto"
}

func marker(a badges.Assignment) (mark string, value string) {
	mark, value, _ = badges.Marker(a.Slot)
	return
}

func projection(t tokens) (key, value string, valid bool) {
	for k, v := range t {
		if k == stateKey || !strings.HasPrefix(k, "wsb_") {
			continue
		}
		if key != "" || len(k) != 6 || k[4] != '0' || k[5] < '1' || k[5] > '8' {
			return "", "", false
		}
		key, value = k, v
	}
	return key, value, true
}

func equal(a, b snapshot) bool {
	return maps.Equal(a.tabs, b.tabs) && maps.EqualFunc(a.spaces, b.spaces, func(a, b space) bool {
		return *a.Count == *b.Count && sameTree(a.Tree, b.Tree) && maps.Equal(a.Tokens, b.Tokens)
	}) && maps.EqualFunc(a.panes, b.panes, func(a, b pane) bool {
		return a.Workspace == b.Workspace && a.Tab == b.Tab && a.Terminal == b.Terminal && maps.Equal(a.Tokens, b.Tokens)
	})
}
