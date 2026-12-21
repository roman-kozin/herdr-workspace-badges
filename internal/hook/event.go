package hook

import (
	"errors"
	"strings"
)

var errEvent = errors.New("invalid hook context")

type event struct {
	name                            string
	workspace, closed               *space
	created, moved                  *pane
	previousPane, previousWorkspace string
}

// ValidAction checks the context before an Action can use the expected parent peer.
func ValidAction(env func(string) string, name string) bool {
	var c struct {
		Correlation string `json:"correlation_id"`
	}
	raw := env("HERDR_PLUGIN_CONTEXT_JSON")
	return env("HERDR_PLUGIN_ACTION_ID") == name && env("HERDR_PLUGIN_EVENT") == "" &&
		env("HERDR_PLUGIN_EVENT_JSON") == "" && len(raw) <= 1<<20 && decode([]byte(raw), &c) == nil && c.Correlation != ""
}

func invocation(env func(string) string) (event, error) {
	name := env("HERDR_PLUGIN_EVENT")
	var e event
	e.name = name
	switch name {
	case "startup", "workspace.created", "workspace.closed", "workspace.updated", "worktree.created", "worktree.opened", "worktree.removed", "pane.created", "pane.moved", "pane.closed", "pane.agent_status_changed":
	default:
		return event{}, errEvent
	}
	var c struct {
		Source      string `json:"invocation_source"`
		Workspace   string `json:"workspace_id"`
		Correlation string `json:"correlation_id"`
	}
	raw := env("HERDR_PLUGIN_CONTEXT_JSON")
	if len(raw) > wireLimit || decode([]byte(raw), &c) != nil {
		return event{}, errEvent
	}
	raw = env("HERDR_PLUGIN_EVENT_JSON")
	if name == "startup" {
		if c.Source != "startup" || c.Correlation != "plugin.startup" || raw != "" || env("HERDR_PLUGIN_ACTION_ID") != "" {
			return event{}, errEvent
		}
		return e, nil
	}
	var msg struct {
		Event string
		Data  struct {
			Type              string
			Workspace         *space
			CreatedWorkspace  *space `json:"created_workspace"`
			WorkspaceID       string `json:"workspace_id"`
			PaneID            string `json:"pane_id"`
			AlreadyOpen       *bool  `json:"already_open"`
			Pane              *pane
			PreviousPane      string `json:"previous_pane_id"`
			PreviousWorkspace string `json:"previous_workspace_id"`
		}
	}
	// Herdr uses the dot name in environment variables, but serde encodes
	// both EventKind and the EventData tag as snake_case in the envelope.
	wireKind := strings.ReplaceAll(name, ".", "_")
	if c.Source != "api" || c.Correlation != name || len(raw) > wireLimit || decode([]byte(raw), &msg) != nil || msg.Event != wireKind || msg.Data.Type != wireKind {
		return event{}, errEvent
	}
	d := msg.Data
	valid := func(w *space) bool { return w != nil && w.ID != "" && w.ID == c.Workspace && w.Tree.valid() }
	switch name {
	case "workspace.created", "worktree.created":
		if !valid(d.Workspace) {
			return event{}, errEvent
		}
		e.workspace = d.Workspace
	case "worktree.opened", "workspace.updated":
		if !valid(d.Workspace) || name == "worktree.opened" && d.AlreadyOpen == nil {
			return event{}, errEvent
		}
		if d.AlreadyOpen != nil && !*d.AlreadyOpen && name == "worktree.opened" {
			e.workspace = d.Workspace
		}
	case "workspace.closed", "worktree.removed":
		if d.WorkspaceID == "" || d.WorkspaceID != c.Workspace || d.Workspace != nil && (!valid(d.Workspace) || d.Workspace.ID != d.WorkspaceID) {
			return event{}, errEvent
		}
		e.closed = d.Workspace
	case "pane.created":
		if d.Pane == nil || d.Pane.ID == "" || d.Pane.Tab == "" || d.Pane.Terminal == "" || d.Pane.Workspace == "" || d.Pane.Workspace != c.Workspace {
			return event{}, errEvent
		}
		e.created = d.Pane
	case "pane.closed", "pane.agent_status_changed":
		if d.PaneID == "" || d.WorkspaceID == "" || d.WorkspaceID != c.Workspace {
			return event{}, errEvent
		}
	case "pane.moved":
		if d.Pane == nil || d.Pane.ID == "" || d.Pane.Tab == "" || d.Pane.Terminal == "" || d.Pane.Workspace == "" || d.Pane.Workspace != c.Workspace || d.PreviousPane == "" || d.PreviousWorkspace == "" {
			return event{}, errEvent
		}
		e.moved = d.Pane
		e.previousPane = d.PreviousPane
		e.previousWorkspace = d.PreviousWorkspace
		if d.CreatedWorkspace != nil && !valid(d.CreatedWorkspace) {
			return event{}, errEvent
		}
		e.workspace = d.CreatedWorkspace
	}
	return e, nil
}

func (e event) newRoot(w space) bool {
	if e.name == "startup" {
		return true
	}
	return e.workspace != nil && e.workspace.ID == w.ID && sameTree(e.workspace.Tree, w.Tree) && !hasReserved(e.workspace.Tokens)
}

func hasReserved(t tokens) bool {
	for k := range t {
		if strings.HasPrefix(k, "wsb_") {
			return true
		}
	}
	return false
}
