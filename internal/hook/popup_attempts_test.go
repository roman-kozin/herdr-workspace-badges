package hook

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type attemptTTY struct {
	wireTTY
	keys   []string
	output strings.Builder
	small  bool
}

func (t *attemptTTY) Size() (int, int, error) {
	if t.small {
		return 52, 11, nil
	}
	return t.wireTTY.Size()
}

func (t *attemptTTY) Write(p []byte) (int, error) { return t.output.Write(p) }

func (t *attemptTTY) ReadKey() (string, error) {
	if len(t.keys) == 0 {
		return "", io.EOF
	}
	key := t.keys[0]
	t.keys = t.keys[1:]
	if key == "shrink" {
		t.small = true
		return "", nil
	}
	return key, nil
}

func TestPopupMetadataRPCAttempts(t *testing.T) {
	const down, right, home, end = "\x1b[B", "\x1b[C", "\x1b[H", "\x1b[F"
	const swap = "Swap with another automatic assignment?"
	const reset = "Type RESET, then Enter. Esc cancels."
	for _, tc := range []struct {
		name, prompt         string
		keys                 []string
		busy, positive, auto bool
	}{
		{"Esc list", "↑↓←→ Move   Enter Select   Esc Close", []string{"\x1b"}, false, false, false},
		{"numeric navigation then Esc", "Blue 33 · Available", []string{home, down, down, down, down, "\x1b"}, false, false, false},
		{"numeric navigation then size failure", "Blue 33 · Available", []string{home, down, down, down, down, "shrink"}, false, false, false},
		{"focus Unpin then Esc", "Keep badge; return to automatic", []string{end, down, "\x1b"}, false, false, false},
		{"focus Reset then Esc", "Reassign all; remove all pins", []string{end, down, down, "\x1b"}, false, false, false},
		{"disabled Unpin", "Already automatic; nothing to unpin", []string{end, down, "\r", "\x1b"}, false, false, true},
		{"Esc swap confirmation", swap, []string{home, right, "\r", "\x1b"}, false, false, false},
		{"Esc reset confirmation", reset, []string{end, down, down, "\r", "\x1b"}, false, false, false},
		{"decline swap", swap, []string{home, right, "\r", "n"}, false, false, false},
		{"decline reset", reset, []string{end, down, down, "\r", "R", "\r"}, false, false, false},
		{"invalid reset", reset, []string{end, down, down, "\r", "R", "x"}, false, false, false},
		{"sequential Reset", "Allocation: sequential", []string{end, down, down, "\r", "R", "E", "S", "E", "T", "\r"}, false, true, false},
		{"busy Action", "", nil, true, false, false},
		{"positive Pin", "Blue square · Available", []string{home, "\r"}, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := popupFixture(t)
			attempts, opens := 0, 0
			// The fake Unix API intercepts the decoded request before selecting a reply.
			a.mu.Lock()
			if tc.auto {
				a.ws[1]["tokens"].(tokens)[stateKey] = "6:auto"
			}
			a.intercept = func(_ *testAPI, method string, _ obj) (any, bool) {
				switch method {
				case "workspace.report_metadata", "pane.report_metadata":
					attempts++
				case "plugin.pane.open":
					opens++
					if opens == 1 {
						return obj{"type": "ok"}, true
					}
					return "ui_busy", true
				}
				return nil, false
			}
			a.mu.Unlock()
			ctx := context.Background()
			if tc.busy {
				env := lookup(pickerEnv(b, false))
				if err := ChangeBadge(ctx, env, b.Peer); err != nil {
					t.Fatal(err)
				}
				a.mu.Lock()
				prime := attempts
				attempts = 0
				a.mu.Unlock()
				if prime != 0 {
					t.Fatalf("priming metadata attempts: %d", prime)
				}
				if err := ChangeBadge(ctx, env, b.Peer); err == nil || !strings.Contains(err.Error(), "already open") {
					t.Fatalf("busy: %v", err)
				}
			} else {
				env := pickerEnv(b, true)
				if tc.name == "sequential Reset" {
					if err := os.WriteFile(filepath.Join(env["HERDR_PLUGIN_CONFIG_DIR"], "config.toml"), []byte(`allocation = "sequential"`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				value, err := encodePopupBinding(b)
				if err != nil {
					t.Fatal(err)
				}
				env[popupEnv] = value
				tty := &attemptTTY{keys: tc.keys}
				err = RunPicker(ctx, lookup(env), tty)
				sizeFailure := tc.name == "numeric navigation then size failure"
				if (err != nil) != sizeFailure || sizeFailure && !strings.Contains(err.Error(), "terminal too small") || !tty.restored || len(tty.keys) != 0 {
					t.Fatalf("picker: %v, restored=%t, unused keys=%d", err, tty.restored, len(tty.keys))
				}
				if tc.prompt == reset && !strings.Contains(tty.output.String(), "Allocation: random") {
					t.Fatal("random Reset mode missing from confirmation")
				}
				if tc.name == "sequential Reset" {
					a.check(t, 1, -1, stateKey, "1:auto")
					a.check(t, 0, -1, stateKey, "2:auto")
				}
				if !strings.Contains(tty.output.String(), tc.prompt) {
					t.Fatalf("picker never displayed %q", tc.prompt)
				}
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if tc.busy && opens != 2 {
				t.Fatalf("open attempts: %d", opens)
			}
			if tc.positive && attempts == 0 || !tc.positive && attempts != 0 {
				t.Fatalf("metadata write attempts: %d", attempts)
			}
		})
	}
}
