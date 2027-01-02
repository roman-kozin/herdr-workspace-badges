package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pickerEnv(b PopupBinding, entry bool) map[string]string {
	env := map[string]string{"HERDR_SOCKET_PATH": b.Socket, "HERDR_PLUGIN_ID": popupPlugin,
		"HERDR_PLUGIN_CONFIG_DIR": filepath.Dir(b.Socket)}
	source, correlation := "keybinding", "keybinding"
	env["HERDR_PLUGIN_ACTION_ID"] = popupAction
	if entry {
		source, correlation = "api", "plugin-pane"
		delete(env, "HERDR_PLUGIN_ACTION_ID")
		env["HERDR_PLUGIN_ENTRYPOINT_ID"] = popupEntry
	}
	raw, _ := json.Marshal(obj{"workspace_id": b.Target.Workspace, "tab_id": b.Target.Tab, "focused_pane_id": b.Target.Pane,
		"invocation_source": source, "correlation_id": correlation, "selected_text": "do not pass"})
	env["HERDR_PLUGIN_CONTEXT_JSON"] = string(raw)
	return env
}

func lookup(m map[string]string) func(string) string {
	return func(key string) string { return m[key] }
}

type wireTTY struct {
	output                        strings.Builder
	entered, restored             bool
	key                           string
	keys                          []string
	readErr, writeErr, restoreErr error
	cancel                        func()
}

func (t *wireTTY) Enter() (func() error, error) {
	t.entered = true
	return func() error {
		t.restored = true
		if t.cancel != nil {
			t.cancel()
		}
		return t.restoreErr
	}, nil
}
func (t *wireTTY) Size() (int, int, error) { return 80, 20, nil }
func (t *wireTTY) ReadKey() (string, error) {
	if len(t.keys) > 0 {
		key := t.keys[0]
		t.keys = t.keys[1:]
		return key, nil
	}
	if t.key == "" && t.readErr == nil {
		return "", io.EOF
	}
	return t.key, t.readErr
}
func (t *wireTTY) Write(p []byte) (int, error) {
	if t.writeErr != nil {
		return 0, t.writeErr
	}
	return t.output.Write(p)
}

func TestChangeBadgeOpensOnce(t *testing.T) {
	for _, kind := range []string{"ok", "ui_busy", "rejected", "unexpected result", "focus drift", "peer mismatch", "wrong action", "hook role", "missing tab", "wrong plugin"} {
		t.Run(kind, func(t *testing.T) {
			a, b := popupFixture(t)
			parent := b.Peer
			env := pickerEnv(b, false)
			calls := 2
			switch kind {
			case "focus drift":
				replacement := b
				replacement.Target = PopupTarget{"a", "a:t1", "pa"}
				env = pickerEnv(replacement, false)
				calls = 1
			case "peer mismatch":
				parent++
				calls = 0
			case "wrong action":
				env["HERDR_PLUGIN_ACTION_ID"] = "clear"
				calls = 0
			case "hook role":
				env["HERDR_PLUGIN_EVENT"] = "startup"
				calls = 0
			case "missing tab":
				replacement := b
				replacement.Target.Tab = ""
				env = pickerEnv(replacement, false)
				calls = 0
			case "wrong plugin":
				env["HERDR_PLUGIN_ID"] = "other"
				calls = 0
			}
			var params obj
			a.mu.Lock()
			a.intercept = func(_ *testAPI, method string, p obj) (any, bool) {
				if method != "plugin.pane.open" {
					return nil, false
				}
				params = p
				switch kind {
				case "rejected":
					return "other_error", true
				case "ui_busy":
					return "ui_busy", true
				case "unexpected result":
					return obj{"type": "plugin_pane_opened"}, true
				default:
					return obj{"type": "ok"}, true
				}
			}
			a.mu.Unlock()
			err := ChangeBadge(context.Background(), lookup(env), parent)
			if (err == nil) != (kind == "ok") || kind == "ui_busy" && err.Error() != "Change Badge popup is already open" || err != nil && strings.Contains(err.Error(), "do not print") {
				t.Fatalf("error: %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.calls != calls {
				t.Fatalf("RPC count: %d != %d", a.calls, calls)
			}
			if calls != 2 {
				if len(a.mutations) != 0 {
					t.Fatal(a.mutations)
				}
				return
			}
			if len(a.mutations) != 1 || a.mutations[0] != "plugin.pane.open" || len(params) != 4 || params["plugin_id"] != popupPlugin || params["entrypoint"] != popupEntry || params["placement"] != "popup" {
				t.Fatal("wrong request shape")
			}
			custom, ok := params["env"].(map[string]any)
			if !ok || len(custom) != 1 {
				t.Fatal("wrong custom env shape")
			}
			raw, ok := custom[popupEnv].(string)
			if !ok {
				t.Fatal("missing custom env")
			}
			received, err := decodePopupBinding(raw)
			if err != nil || received != b {
				t.Fatalf("binding: %+v %v", received, err)
			}
		})
	}
}

func TestRunPickerRejectsMismatchAndCancels(t *testing.T) {
	for _, kind := range []string{"Esc", "EOF", "output failure", "restore failure", "cancel during restore", "wrong popup role", "wrong source", "wrong entry ID", "opening on another target", "wrong socket", "wrong device", "wrong inode", "wrong peer", "wrong root role", "wrong target role", "oversized env", "invalid env", "duplicate context"} {
		t.Run(kind, func(t *testing.T) {
			a, b := popupFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tty := wireTTY{key: "\x1b"}
			env := pickerEnv(b, true)
			entered := false
			calls := 0
			switch kind {
			case "Esc", "EOF", "output failure", "restore failure", "cancel during restore":
				entered = true
				calls = 1
			}
			switch kind {
			case "EOF":
				tty.readErr = io.EOF
			case "output failure":
				tty.writeErr = errors.New("write failed")
			case "restore failure":
				tty.keys = []string{"\x1b[H", "\r"}
				tty.restoreErr = errors.New("restore failed")
			case "cancel during restore":
				tty.keys = []string{"\x1b[H", "\r"}
				tty.cancel = cancel
			case "wrong popup role":
				env["HERDR_PLUGIN_ACTION_ID"] = popupAction
			case "wrong source":
				env["HERDR_PLUGIN_CONTEXT_JSON"] = strings.Replace(env["HERDR_PLUGIN_CONTEXT_JSON"], `"api"`, `"keybinding"`, 1)
			case "wrong entry ID":
				env["HERDR_PLUGIN_ENTRYPOINT_ID"] = "other"
			case "opening on another target":
				replacement := b
				replacement.Target.Tab = "other"
				env = pickerEnv(replacement, true)
			case "wrong socket":
				env["HERDR_SOCKET_PATH"] += ".other"
			case "wrong device":
				b.Dev++
			case "wrong inode":
				b.Inode++
			case "wrong peer":
				b.Peer++
			case "wrong root role":
				b.RootRole = "standalone"
				calls = 1
			case "wrong target role":
				b.TargetRole = "primary"
				calls = 1
			case "duplicate context":
				env["HERDR_PLUGIN_CONTEXT_JSON"] = `{"tab_id":"other",` + env["HERDR_PLUGIN_CONTEXT_JSON"][1:]
			}
			var err error
			env[popupEnv], err = encodePopupBinding(b)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "oversized env":
				env[popupEnv] = strings.Repeat("a", popupLimit+1)
			case "invalid env":
				env[popupEnv] += "\n"
			}
			err = RunPicker(ctx, lookup(env), &tty)
			if (err == nil) != (kind == "Esc" || kind == "EOF") || tty.entered != entered || tty.restored != entered {
				t.Fatalf("picker: %v, entered=%t restored=%t", err, tty.entered, tty.restored)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.calls != calls || len(a.mutations) != 0 {
				t.Fatalf("RPCs=%d mutations=%v", a.calls, a.mutations)
			}
		})
	}
}

func TestChangeBadgeCLIContext(t *testing.T) {
	for _, tc := range []struct {
		source, correlation string
		ok                  bool
	}{
		{"cli", "cli:plugin", true}, {"cli", "keybinding", false},
		{"keybinding", "keybinding", true}, {"keybinding", "cli:plugin", false},
		{"api", "action-rpc", true},
	} {
		env := map[string]string{
			"HERDR_PLUGIN_ID": popupPlugin, "HERDR_PLUGIN_ACTION_ID": popupAction,
			"HERDR_PLUGIN_CONTEXT_JSON": fmt.Sprintf(`{"workspace_id":"w","tab_id":"t","focused_pane_id":"p","invocation_source":%q,"correlation_id":%q}`, tc.source, tc.correlation),
		}
		if _, err := popupContext(lookup(env), false); (err == nil) != tc.ok {
			t.Errorf("%s/%s: %v", tc.source, tc.correlation, err)
		}
	}
}

func TestChangeBadgeToPickerCommit(t *testing.T) {
	a, b := popupFixture(t)
	action := pickerEnv(b, false)
	action["HERDR_PLUGIN_CONTEXT_JSON"] = strings.NewReplacer(`"invocation_source":"keybinding"`, `"invocation_source":"api"`, `"correlation_id":"keybinding"`, `"correlation_id":"action-rpc"`).Replace(action["HERDR_PLUGIN_CONTEXT_JSON"])
	var value string
	a.mu.Lock()
	a.intercept = func(_ *testAPI, method string, p obj) (any, bool) {
		if method != "plugin.pane.open" {
			return nil, false
		}
		value = p["env"].(map[string]any)[popupEnv].(string)
		return obj{"type": "ok"}, true
	}
	a.mu.Unlock()
	if err := ChangeBadge(context.Background(), lookup(action), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	received := value
	a.mu.Unlock()
	env := pickerEnv(b, true)
	env[popupEnv] = received
	tty := wireTTY{keys: []string{"\x1b[H", "\r"}} // Pin free slot 1 on the root, not the linked Space.
	if err := RunPicker(context.Background(), lookup(env), &tty); err != nil || !tty.restored {
		t.Fatalf("commit: %v restored=%t", err, tty.restored)
	}
	a.check(t, 1, -1, stateKey, "1:pinned")
	a.check(t, 2, -1, stateKey, "")
}
