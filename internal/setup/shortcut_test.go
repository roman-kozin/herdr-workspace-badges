package setup

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestShortcutCandidate(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        ShortcutDecision
	}{
		{"empty table", "[keys]\n", ShortcutAdd},
		{"remap comments CRLF", "[keys]\r\n# keep this\r\nnext_tab = ''\r\nnew_tab = 'prefix+g'\r\n", ShortcutAdd},
		{"direct and navigate", "[keys]\nnew_tab = 'f12'\nnavigate_pane_left = 'F12'\n", ShortcutAdd},
		{"modified", "[keys]\nnext_tab = 'prefix+option+F012'\nprefix = ['ctrl+b', 'shift+f12']\n", ShortcutAdd},
		{"indexed", "[keys.indexed]\ntabs = 'alt'\n", ShortcutAdd},
		{"unknown indexed", "[keys.indexed]\ntabs = 'alt+unknown-modifier'\n", ShortcutSkip},
		{"nested keys", "[ui.sidebar.agents.rows_by_agent]\nkeys = [['agent']]\n", ShortcutAdd},
		{"commands and multiline", "description = '''\nkeys.prefix = 'f12'\n'''\n[[keys.command]]\nkey = ['prefix+j', 'prefix+k']\ncommand = 'custom'\n", ShortcutAdd},
		{"extra prefix", "[keys]\nprefix = 'ctrl+a'\nextra_prefixes = ['ctrl+b', ' F012 ']\n", ShortcutSkip},
		{"prefix", "[keys]\nprefix = 'f12'\n", ShortcutSkip},
		{"remap alias", "[keys]\nnext_tab = ' prefix+ F012 '\n", ShortcutSkip},
		{"second item", "[[keys.command]]\nkey = ['prefix+j', 'prefix+f12']\ncommand = 'custom'\n", ShortcutSkip},
		{"second command", "[[keys.command]]\nkey = 'prefix+j'\ncommand = 'first'\n[[keys.command]]\nkey = 'prefix+F12'\ncommand = 'second'\n", ShortcutSkip},
		{"short own action", "[[keys.command]]\nkey = 'prefix+j'\ntype = 'plugin_action'\ncommand = 'change-badge'\n", ShortcutPreserve},
		{"qualified own action", "[[keys.command]]\nkey = 'prefix+j'\ntype = 'plugin_action'\ncommand = 'herdr-workspace-badges.change-badge'\n", ShortcutPreserve},
		{"inline", "keys = { next_tab = 'prefix+j' }\n", ShortcutSkip},
		{"dotted", "keys.next_tab = 'prefix+j'\n", ShortcutSkip},
		{"unknown syntax", "[keys]\nnext_tab = 'PREFIX+f12'\n", ShortcutSkip},
		{"unknown field", "[keys]\nnew_feature = 'prefix+j'\n", ShortcutSkip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := []byte(tc.input)
			candidate, decision, err := shortcutCandidate(original)
			if err != nil || decision != tc.want {
				t.Fatalf("decision=%q err=%v", decision, err)
			}
			if tc.want != ShortcutAdd {
				if !bytes.Equal(candidate, original) {
					t.Fatal("skip or preserve changed bytes")
				}
				return
			}
			block := defaultShortcut
			if strings.Contains(tc.input, "\r\n") {
				block = strings.ReplaceAll(block, "\n", "\r\n")
			}
			if string(candidate) != tc.input+block {
				t.Fatal("existing bytes or line endings changed")
			}
			again, d, err := shortcutCandidate(candidate)
			if err != nil || d != ShortcutPreserve || !bytes.Equal(again, candidate) {
				t.Fatalf("repeat: %s %v", d, err)
			}
		})
	}
	for _, invalid := range []string{"[keys", "[keys]\nnext_tab='x'\nnext_tab='y'"} {
		if candidate, _, err := shortcutCandidate([]byte(invalid)); candidate != nil || !errors.Is(err, ErrInvalidTOML) {
			t.Fatalf("invalid TOML: %v", err)
		}
	}
}

func TestShortcutCandidateSizeLimit(t *testing.T) {
	for _, extra := range []int{0, 1} {
		data := []byte("#" + strings.Repeat("x", configLimit-len(defaultShortcut)-2+extra) + "\n")
		candidate, decision, err := shortcutCandidate(data)
		if err != nil || extra == 0 && (decision != ShortcutAdd || len(candidate) != configLimit) ||
			extra == 1 && (decision != ShortcutSkip || !bytes.Equal(candidate, data)) {
			t.Fatalf("extra=%d: decision=%q size=%d err=%v", extra, decision, len(candidate), err)
		}
	}
}
