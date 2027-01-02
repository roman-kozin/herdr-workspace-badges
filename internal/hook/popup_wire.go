package hook

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/roman-kozin/herdr-workspace-badges/internal/popup"
	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

const (
	popupPlugin = "herdr-workspace-badges"
	popupAction = "change-badge"
	popupEntry  = "badge-picker"
	popupEnv    = "WSB_POPUP_TARGET"
	popupLimit  = 4096
)

func popupID(id string) bool {
	return len(id) > 0 && len(id) <= 256 && utf8.ValidString(id) && strings.IndexFunc(id, unicode.IsControl) < 0
}

func popupContext(env func(string) string, entry bool) (PopupTarget, error) {
	var c struct {
		Workspace   string `json:"workspace_id"`
		Tab         string `json:"tab_id"`
		Pane        string `json:"focused_pane_id"`
		Source      string `json:"invocation_source"`
		Correlation string `json:"correlation_id"`
	}
	raw := env("HERDR_PLUGIN_CONTEXT_JSON")
	if env("HERDR_PLUGIN_ID") != popupPlugin || env("HERDR_PLUGIN_EVENT") != "" || env("HERDR_PLUGIN_EVENT_JSON") != "" ||
		len(raw) > 1<<20 || decode([]byte(raw), &c) != nil || !popupID(c.Workspace) || !popupID(c.Tab) || !popupID(c.Pane) || !popupID(c.Correlation) {
		return PopupTarget{}, errEvent
	}
	actionID, entryID := env("HERDR_PLUGIN_ACTION_ID"), env("HERDR_PLUGIN_ENTRYPOINT_ID")
	if entry {
		if actionID != "" || entryID != popupEntry || c.Source != "api" || c.Correlation != "plugin-pane" {
			return PopupTarget{}, errEvent
		}
	} else if actionID != popupAction || entryID != "" || !(c.Source == "api" ||
		c.Source == "keybinding" && c.Correlation == "keybinding" ||
		c.Source == "cli" && c.Correlation == "cli:plugin") {
		return PopupTarget{}, errEvent
	}
	return PopupTarget{c.Workspace, c.Tab, c.Pane}, nil
}

func encodePopupBinding(b PopupBinding) (string, error) {
	if !utf8.ValidString(b.Socket) || strings.ContainsRune(b.Socket, 0) || !popupID(b.Root) || b.Inode == 0 || b.Peer <= 1 {
		return "", errEvent
	}
	raw, err := json.Marshal(b)
	if err != nil || base64.RawURLEncoding.EncodedLen(len(raw)) > popupLimit {
		return "", errEvent
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodePopupBinding(value string) (PopupBinding, error) {
	var b PopupBinding
	if len(value) == 0 || len(value) > popupLimit {
		return b, errEvent
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || decode(raw, &b) != nil {
		return b, errEvent
	}
	canonical, err := encodePopupBinding(b)
	if err != nil || canonical != value {
		return b, errEvent
	}
	return b, nil
}

// ChangeBadge opens at most one popup. The Action's expected peer is its
// Herdr parent; the picker independently checks that same OS peer over RPC.
func ChangeBadge(ctx context.Context, env func(string) string, parent int) error {
	return changeBadge(ctx, env, parent, nil)
}

func ChangeBadgeWithSetup(ctx context.Context, env func(string) string, lookup func(string) (string, bool), parent int) error {
	return changeBadge(ctx, env, parent, lookup)
}

func changeBadge(ctx context.Context, env func(string) string, parent int, lookup func(string) (string, bool)) error {
	target, err := popupContext(env, false)
	if err != nil {
		return err
	}
	e, err := localEndpoint(env("HERDR_SOCKET_PATH"), parent)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	s, err := e.snapshot(ctx)
	if err != nil {
		return err
	}
	roots, _ := workspaceRoots(s)
	root := roots[target.Workspace]
	stat := e.inode.Sys().(*syscall.Stat_t)
	b := PopupBinding{Socket: e.path, Dev: uint64(stat.Dev), Inode: uint64(stat.Ino), Peer: e.parent,
		Target: target, Root: root, TargetRole: popupRole(s.spaces[target.Workspace]), RootRole: popupRole(s.spaces[root])}
	if root == "" || !b.matches(s) {
		return errStale
	}
	if _, warn := plan(s, nil); warn {
		return errUnresolved
	}
	if lookup != nil && s.version == "0.9.5" {
		b.Setup = true
		b.Config, _ = setup.ServerConfigPath(lookup)
	}
	value, err := encodePopupBinding(b)
	if err != nil {
		return err
	}
	params := struct {
		Plugin     string            `json:"plugin_id"`
		Entrypoint string            `json:"entrypoint"`
		Placement  string            `json:"placement"`
		Env        map[string]string `json:"env"`
	}{popupPlugin, popupEntry, "popup", map[string]string{popupEnv: value}}
	var reply struct{ Type string }
	if err := e.rpc(ctx, "plugin.pane.open", params, &reply); err != nil {
		if errors.Is(err, rpcError("ui_busy")) {
			return errors.New("Change Badge popup is already open")
		}
		return err
	}
	if reply.Type != "ok" {
		return errWire
	}
	return nil
}

func RunPicker(ctx context.Context, env func(string) string, tty popup.Terminal) error {
	return runPicker(ctx, env, tty, nil)
}

func RunPickerWithSetup(ctx context.Context, env func(string) string, tty popup.Terminal, ops func() (setup.Ops, error)) error {
	return runPicker(ctx, env, tty, ops)
}

func runPicker(ctx context.Context, env func(string) string, tty popup.Terminal, ops func() (setup.Ops, error)) error {
	target, err := popupContext(env, true)
	if err != nil {
		return err
	}
	b, err := decodePopupBinding(env(popupEnv))
	if err != nil {
		return err
	}
	session, view, err := OpenPopup(ctx, env("HERDR_SOCKET_PATH"), b, target)
	if err != nil {
		return err
	}
	session.endpoint.allocation = managedAllocation(env)
	if ops != nil && session.expected.version == "0.9.5" {
		if !b.Setup || b.Config == "" {
			return showSetupError(tty, "Config target could not be verified.", "Use manual Setup.")
		}
		ready, err := session.runSetup(ctx, tty, ops, env("HERDR_PLUGIN_CONFIG_DIR"))
		if err != nil || !ready {
			return err
		}
	}
	var sequential bool
	choice, err := popup.Choose(tty, view, func() (string, error) {
		mode, err := session.endpoint.allocation()
		sequential = mode
		if mode {
			return "sequential", err
		}
		return "random", err
	})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, err = session.Apply(ctx, choice, sequential)
	return err
}
