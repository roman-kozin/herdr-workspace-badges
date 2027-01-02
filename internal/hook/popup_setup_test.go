package hook

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

func TestVerifySetupActionComputesCandidate(t *testing.T) {
	_, b := popupFixture(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	other := filepath.Join(dir, "different.toml")
	p, err := setup.PlanPopup(path, setup.RealOps())
	if err != nil {
		t.Fatal(err)
	}
	env := pickerEnv(b, false)
	env["HERDR_PLUGIN_ACTION_ID"] = setupProofAction
	env["HERDR_PLUGIN_CONTEXT_JSON"] = fmt.Sprintf(`{"correlation_id":"wsb-setup:%s"}`, p.Digest)
	for _, target := range []string{path, other} {
		var stdout bytes.Buffer
		err := VerifySetupAction(context.Background(), lookup(env), func(key string) (string, bool) {
			return target, key == "HERDR_CONFIG_PATH"
		}, b.Peer, &stdout)
		if target == path && (err != nil || stdout.String() != p.Digest+"\n") || target == other && (err == nil || stdout.Len() != 0) {
			t.Fatalf("verification for %q: %v", target, err)
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("Action wrote to config directory: %v, %v", files, err)
	}
}

func TestPopupSetupRejectsMissingSharedConfigTarget(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"config.toml", "Config.toml"} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(alias, name)
			s := PopupSession{binding: PopupBinding{Config: file}}
			tty := wireTTY{keys: []string{"\r"}}
			ready, err := s.runSetup(context.Background(), &tty, func() (setup.Ops, error) {
				t.Fatal("shared target reached Setup writer")
				return setup.Ops{}, nil
			}, dir)
			if ready || err != nil || !strings.Contains(tty.output.String(), "must be separate") {
				t.Fatalf("shared target refusal: %v %v %q", ready, err, tty.output.String())
			}
			if _, err := os.Lstat(file); !os.IsNotExist(err) {
				t.Fatalf("allocation file should remain absent: %v", err)
			}
		})
	}
}

func TestPopupSetupFlow(t *testing.T) {
	for _, mode := range []string{"cancel", "applied", "applied-lf", "preserve", "skip", "partial", "failed", "wrong-log", "wrong-candidate", "drift", "compatible", "wrong-peer", "allocation refused", "allocation cleanup", "allocation after publish", "allocation sequential"} {
		t.Run(mode, func(t *testing.T) {
			a, b := popupFixture(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			original := []byte("# keep me\n" + string(setup.StandardSkeleton()) + "\n[keys]\nnew_tab = \"prefix+c\"\n")
			wantEffect := "Add the Change Badge shortcut: prefix+f12."
			switch mode {
			case "preserve":
				original = append(original, []byte("\n[[keys.command]]\nkey = 'prefix+j'\ntype = 'plugin_action'\ncommand = 'change-badge'\n")...)
				wantEffect = "Keep your existing Change Badge shortcut."
			case "skip":
				original = append(original, []byte("\n[[keys.command]]\nkey = 'prefix+F012'\ncommand = 'custom'\n")...)
				wantEffect = "Shortcut skipped: prefix+f12 not verified free."
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			var invocations, reloads int
			var row obj
			var value string
			a.mu.Lock()
			a.intercept = func(api *testAPI, method string, params obj) (any, bool) {
				switch method {
				case "session.snapshot":
					if mode == "compatible" || mode == "wrong-peer" {
						intercept := api.intercept
						api.intercept = nil
						result, ok := api.result(method, params)
						api.intercept = intercept
						result.(obj)["snapshot"].(obj)["version"] = "0.9.6"
						return result, ok
					}
				case "plugin.pane.open":
					value = params["env"].(map[string]any)[popupEnv].(string)
					return obj{"type": "ok"}, true
				case "plugin.action.invoke":
					invocations++
					p, err := setup.PlanPopup(path, setup.RealOps())
					if err != nil {
						t.Error(err)
						return obj{}, true
					}
					if params["context"].(map[string]any)["correlation_id"] != "wsb-setup:"+p.Digest {
						t.Error("correlation did not bind computed candidate")
					}
					row = obj{"plugin_id": popupPlugin, "action_id": setupProofAction, "log_id": fmt.Sprintf("exact-%d", invocations), "command": []string{"./herdr-workspace-badges", setupProofAction}}
					return obj{"type": "plugin_action_invoked", "log": row}, true
				case "plugin.log.list":
					p, err := setup.PlanPopup(path, setup.RealOps())
					if err != nil {
						t.Error(err)
						return obj{}, true
					}
					actual := obj{}
					for k, v := range row {
						actual[k] = v
					}
					actual["status"], actual["stdout"], actual["stderr"], actual["exit_code"] = "succeeded", p.Digest+"\n", "", 0
					if mode == "wrong-log" {
						actual["log_id"] = "other"
					}
					if mode == "wrong-candidate" {
						actual["stdout"] = strings.Repeat("a", 64) + "\n"
					}
					return obj{"type": "plugin_log_list", "logs": []obj{actual}}, true
				case "server.reload_config":
					reloads++
					status := mode
					if mode == "applied-lf" || mode == "preserve" || mode == "skip" || mode == "allocation sequential" {
						status = "applied"
					}
					return obj{"type": "config_reload", "status": status, "diagnostics": []string{}}, true
				}
				return nil, false
			}
			a.mu.Unlock()
			if err := ChangeBadgeWithSetup(context.Background(), lookup(pickerEnv(b, false)), func(key string) (string, bool) {
				if mode == "compatible" || mode == "wrong-peer" {
					t.Error("compatible picker read config selector")
				}
				return path, key == "HERDR_CONFIG_PATH"
			}, b.Peer); err != nil {
				t.Fatal(err)
			}
			a.mu.Lock()
			binding, err := decodePopupBinding(value)
			a.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "compatible" || mode == "wrong-peer" {
				if binding.Setup || binding.Config != "" {
					t.Fatal("compatible action sent Setup binding")
				}
				// Even a supplied Setup binding cannot route a fresh 0.9.6 snapshot into Setup.
				binding.Setup, binding.Config = true, filepath.Join(path, "unreadable")
				if mode == "wrong-peer" {
					binding.Peer++
				}
			}
			env := pickerEnv(b, true)
			env[popupEnv], err = encodePopupBinding(binding)
			if err != nil {
				t.Fatal(err)
			}
			tty := wireTTY{keys: []string{"\r", "\r"}}
			switch mode {
			case "compatible", "wrong-peer":
				tty.keys = []string{"\x1b[H", "\r"}
			case "applied-lf":
				tty.keys = []string{"\n", "\r"}
			case "cancel":
				tty.keys = []string{"a", "A", "\x1b"}
			case "wrong-log", "wrong-candidate":
				tty.keys = []string{"\r"}
			case "drift":
				tty.keys = []string{"\r", "\n", "\r"}
				tty.cancel = func() {
					tty.cancel = nil
					if err := os.WriteFile(path, append(bytes.Clone(original), []byte("\n[[keys.command]]\nkey = \"prefix+F012\"\ncommand = \"custom\"\n")...), 0600); err != nil {
						t.Error(err)
					}
				}
			}
			beforeOps := 0
			allocationCase := strings.HasPrefix(mode, "allocation ")
			allocationFile := filepath.Join(env["HERDR_PLUGIN_CONFIG_DIR"], "config.toml")
			if allocationCase {
				a.mu.Lock()
				a.ws = append(a.ws, ws("new", 0, nil))
				a.mu.Unlock()
				value := `allocation = "invalid"`
				if mode == "allocation sequential" || mode == "allocation after publish" {
					value = `allocation = "sequential"`
				}
				if err := os.WriteFile(allocationFile, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err = RunPickerWithSetup(context.Background(), lookup(env), &tty, func() (setup.Ops, error) {
				beforeOps++
				ops := setup.RealOps()
				if mode == "allocation cleanup" {
					ops.Remove = func(string) error { return os.ErrPermission }
				}
				if mode == "allocation after publish" {
					ops.Rename = func(from, to string) error {
						if err := os.Rename(from, to); err != nil {
							return err
						}
						return os.WriteFile(allocationFile, []byte(`allocation = "invalid"`), 0600)
					}
				}
				return ops, nil
			})
			if mode == "wrong-peer" {
				if err == nil || tty.entered {
					t.Fatal("wrong peer reached popup")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			a.mu.Lock()
			calls, res := invocations, reloads
			writes := 0
			for _, method := range a.mutations {
				if method != "plugin.pane.open" && method != "plugin.action.invoke" && method != "plugin.log.list" && method != "server.reload_config" {
					writes++
				}
			}
			a.mu.Unlock()
			if allocationCase {
				if mode == "allocation sequential" {
					if res != 1 || writes != 1 || bytes.Equal(data, original) || len(tty.keys) != 1 {
						t.Fatalf("sequential Setup: reload=%d writes=%d", res, writes)
					}
					a.check(t, 3, -1, stateKey, "1:auto")
					return
				}
				want := map[string]string{"allocation refused": "Invalid or unavailable plugin allocation config", "allocation cleanup": "not confirmed", "allocation after publish": "Config written; Refresh refused allocation config"}[mode]
				if res != 0 || writes != 0 || bytes.Equal(data, original) == (mode == "allocation after publish") || !strings.Contains(tty.output.String(), want) {
					t.Fatalf("allocation Setup: reload=%d writes=%d output=%q", res, writes, tty.output.String())
				}
				return
			}
			switch mode {
			case "compatible":
				if calls != 0 || beforeOps != 0 || res != 0 || !bytes.Equal(data, original) {
					t.Fatal("compatible picker invoked Setup")
				}
				a.check(t, 1, -1, stateKey, "1:pinned")
			case "applied", "applied-lf", "preserve", "skip", "partial", "failed":
				if calls != 2 || beforeOps != 1 || res != 1 || !bytes.Contains(data, []byte("$wsb_01")) || !bytes.Contains(data, []byte("# keep me")) {
					t.Fatalf("unexpected result: proof=%d ops=%d reload=%d", calls, beforeOps, res)
				}
				if !strings.Contains(tty.output.String(), wantEffect) {
					t.Fatalf("preview missing %q", wantEffect)
				}
				if mode == "preserve" || mode == "skip" {
					if bytes.Contains(data, []byte(`key = "prefix+f12"`)) || !bytes.Contains(data, original[bytes.Index(original, []byte("[keys]")):]) {
						t.Fatal("existing shortcut settings changed")
					}
				} else if !bytes.Contains(data, []byte(`key = "prefix+f12"`)) {
					t.Fatal("previewed shortcut missing")
				}
				want := 1
				if mode == "partial" || mode == "failed" {
					want = 0
				}
				if len(tty.keys) != want {
					t.Fatalf("unexpected additional prompt: remaining keys %q", tty.keys)
				}
				if mode == "applied" {
					next := wireTTY{keys: []string{"\x1b[H", "\r"}}
					if err := RunPickerWithSetup(context.Background(), lookup(env), &next, func() (setup.Ops, error) { t.Fatal("Setup called instead of picker"); return setup.Ops{}, nil }); err != nil {
						t.Fatal(err)
					}
					a.check(t, 1, -1, stateKey, "1:pinned")
				}
			default:
				if beforeOps != 0 || writes != 0 || res != 0 || (!bytes.Equal(data, original) && mode != "drift") || bytes.Contains(data, []byte("$wsb_01")) {
					t.Fatalf("refusal wrote: ops=%d metadata=%d reload=%d", beforeOps, writes, res)
				}
				if mode == "drift" && (calls != 1 || len(tty.keys) != 1 || !bytes.Contains(data, []byte(`key = "prefix+F012"`))) {
					t.Fatalf("drift did not stop after the original preview: calls=%d remaining keys=%q", calls, tty.keys)
				}
			}
		})
	}
}
