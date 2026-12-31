package setup

import (
	"bytes"
	"reflect"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

// ShortcutDecision describes the optional edit. STOP is represented by a
// planning or guarded writer error, not by a publishable candidate.
type ShortcutDecision string

const (
	ShortcutAdd      ShortcutDecision = "add"
	ShortcutPreserve ShortcutDecision = "preserve"
	ShortcutSkip     ShortcutDecision = "skip"
)

// KeysConfigOverlay in Herdr v0.9.5 (2ecf19a9, config/model.rs).
const bindingFields = " help settings new_workspace new_worktree open_worktree remove_worktree rename_workspace close_workspace workspace_picker goto navigate_workspace_up navigate_workspace_down navigate_pane_left navigate_pane_down navigate_pane_up navigate_pane_right detach reload_config open_notification_target previous_workspace next_workspace previous_agent next_agent focus_agent new_tab rename_tab previous_tab next_tab move_tab_previous move_tab_next switch_tab switch_workspace close_tab rename_pane edit_scrollback clear_pane copy_mode focus_pane_left focus_pane_down focus_pane_up focus_pane_right swap_pane_left swap_pane_down swap_pane_up swap_pane_right cycle_pane_next cycle_pane_previous last_pane split_vertical split_horizontal close_pane zoom fullscreen resize_mode resize_pane_left resize_pane_down resize_pane_up resize_pane_right toggle_sidebar "

// Match only a proven subset of keybinds.rs: an exact lowercase prefix+
// trigger, trimmed case-insensitive key/modifier tokens, and numeric F keys.
// shortcut: skip unfamiliar expressions, until Herdr exports resolved bindings.
func bindingF12(raw string, prefixKey bool) (conflict, known bool) {
	raw = strings.TrimSpace(raw)
	body, prefixed := strings.CutPrefix(raw, "prefix+")
	if raw == "" {
		return false, !prefixKey
	}
	if prefixed && prefixKey {
		return false, false
	}
	if body == "+" {
		return false, true
	}
	parts := strings.Split(body, "+")
	key := ""
	modified := false
	for _, part := range parts {
		token := strings.ToLower(strings.TrimSpace(part))
		if keyModifier(token) {
			modified = true
		} else {
			if token == "" || key != "" {
				return false, false
			}
			key = token
		}
	}
	if len(key) == 1 && key[0] >= 33 && key[0] <= 126 {
		return false, true
	}
	switch key {
	case "1..9":
		return false, !prefixKey
	case "space", "enter", "return", "esc", "escape", "tab", "backspace", "bs", "left", "right", "up", "down", "minus", "comma", "period", "slash", "backslash", "quote", "double_quote", "double-quote", "semicolon", "colon", "percent", "ampersand", "backtick", "plus":
		return false, true
	}
	digits, ok := strings.CutPrefix(key, "f")
	if !ok || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return false, false
	}
	n, err := strconv.ParseUint(digits, 10, 8)
	return n == 12 && !modified && (prefixed || prefixKey), err == nil
}

func keyModifier(token string) bool {
	switch strings.ToLower(strings.TrimSpace(token)) {
	case "ctrl", "control", "shift", "alt", "option", "meta", "cmd", "command", "super", "hyper":
		return true
	}
	return false
}

func safeIndexedModifiers(label string) bool {
	if strings.TrimSpace(label) == "" {
		return true
	}
	for _, part := range strings.Split(label, "+") {
		if !keyModifier(part) {
			return false
		}
	}
	return true
}

func safeBindings(value any, prefix bool) bool {
	safe := func(raw string) bool { conflict, known := bindingF12(raw, prefix); return known && !conflict }
	switch v := value.(type) {
	case string:
		return safe(v)
	case []any:
		if prefix && len(v) == 0 {
			return false
		}
		for _, item := range v {
			s, ok := item.(string)
			if !ok || !safe(s) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func shortcutDecision(keys map[string]any) ShortcutDecision {
	if rows, ok := keys["command"].([]any); ok {
		for _, row := range rows {
			entry, _ := row.(map[string]any)
			command, _ := entry["command"].(string)
			if entry["type"] == "plugin_action" && (strings.TrimSpace(command) == "change-badge" || strings.TrimSpace(command) == "herdr-workspace-badges.change-badge") {
				return ShortcutPreserve
			}
		}
	}
	for field, value := range keys {
		switch {
		case field == "prefix" || field == "extra_prefixes":
			if !safeBindings(value, true) {
				return ShortcutSkip
			}
		case field == "command":
			rows, ok := value.([]any)
			if !ok {
				return ShortcutSkip
			}
			for _, row := range rows {
				entry, ok := row.(map[string]any)
				if !ok || !safeBindings(entry["key"], false) {
					return ShortcutSkip
				}
			}
		case strings.Contains(bindingFields, " "+field+" ") && field != "" && !strings.Contains(field, " "):
			if !safeBindings(value, false) {
				return ShortcutSkip
			}
		case field == "remote_image_paste":
			s, ok := value.(string)
			if !ok || !safeBindings(s, false) {
				return ShortcutSkip
			}
		case field == "indexed": // Legacy modifier-only indexed bindings expand to 1–9, not F12.
			indexed, ok := value.(map[string]any)
			if !ok {
				return ShortcutSkip
			}
			for k, v := range indexed {
				if label, ok := v.(string); !ok || !safeIndexedModifiers(label) || (k != "tabs" && k != "workspaces" && k != "agents") {
					return ShortcutSkip
				}
			}
		default:
			return ShortcutSkip
		}
	}
	return ShortcutAdd
}

func shortcutCandidate(data []byte) ([]byte, ShortcutDecision, error) {
	var original map[string]any
	if toml.Unmarshal(data, &original) != nil {
		return nil, "", ErrInvalidTOML
	}
	keys, ok := original["keys"].(map[string]any)
	if _, present := original["keys"]; present && !ok {
		return data, ShortcutSkip, nil
	}
	if decision := shortcutDecision(keys); decision != ShortcutAdd {
		return data, decision, nil
	}
	// Do not extend inline/dotted keys definitions, even if a TOML decoder
	// happens to accept a second definition. Inspect expressions, not text.
	var p unstable.Parser
	p.Reset(data)
	root, inKeys := true, false
	for p.NextExpression() {
		n := p.Expression()
		it := n.Key()
		if !it.Next() {
			continue
		}
		first := string(it.Node().Data)
		dotted := it.Next()
		switch n.Kind {
		case unstable.Table, unstable.ArrayTable:
			root, inKeys = false, first == "keys"
		case unstable.KeyValue:
			if inKeys && dotted || root && first == "keys" {
				return data, ShortcutSkip, nil
			}
		}
	}
	if p.Error() != nil {
		return nil, "", ErrInvalidTOML
	}
	block := defaultShortcut
	if bytes.Contains(data, []byte("\r\n")) {
		block = strings.ReplaceAll(block, "\n", "\r\n")
	}
	if len(block) > configLimit-len(data) {
		return data, ShortcutSkip, nil
	}
	candidate := append(bytes.Clone(data), block...)
	var updated map[string]any
	if toml.Unmarshal(candidate, &updated) != nil {
		return data, ShortcutSkip, nil
	}
	var addition struct{ Keys struct{ Command []any } }
	if toml.Unmarshal([]byte(defaultShortcut), &addition) != nil {
		return nil, "", ErrInvalidTOML
	}
	if keys == nil {
		keys = map[string]any{}
		original["keys"] = keys
	}
	commands, _ := keys["command"].([]any)
	keys["command"] = append(commands, addition.Keys.Command...)
	if !reflect.DeepEqual(original, updated) {
		return data, ShortcutSkip, nil
	}
	return candidate, ShortcutAdd, nil
}
