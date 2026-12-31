package hook

import (
	"context"
	"strings"
	"testing"
)

func TestPrepareUninstall(t *testing.T) {
	for _, mode := range []string{"verified", "collision", "partial", "wrong-peer", "not-cli", "popup-busy"} {
		t.Run(mode, func(t *testing.T) {
			a, b := popupFixture(t)
			parent := b.Peer
			env := pickerEnv(b, false)
			env["HERDR_PLUGIN_ACTION_ID"] = uninstallAction
			if mode != "not-cli" {
				env["HERDR_PLUGIN_CONTEXT_JSON"] = `{"invocation_source":"cli","correlation_id":"cli:plugin"}`
			}
			if mode == "wrong-peer" {
				parent++
			}
			var shown string
			var paneEnv map[string]any
			writes := 0
			a.mu.Lock()
			root := a.ws[1]["tokens"].(tokens)
			root["other"] = "preserved"
			if mode == "collision" {
				root["wsb_06"] = "foreign"
			}
			a.intercept = func(_ *testAPI, method string, params obj) (any, bool) {
				switch method {
				case "plugin.pane.open":
					if params["entrypoint"] != uninstallEntry {
						t.Error("unexpected entrypoint")
					}
					paneEnv = params["env"].(map[string]any)
					shown = paneEnv[uninstallResultEnv].(string)
					if mode == "popup-busy" {
						return obj{"type": "unexpected"}, true
					}
					return obj{"type": "ok"}, true
				case "workspace.report_metadata", "pane.report_metadata":
					writes++
					if mode == "partial" && writes == 2 {
						return obj{"type": "unexpected"}, true
					}
				case "session.snapshot":
				default:
					t.Errorf("unexpected RPC: %s", method)
				}
				return nil, false
			}
			a.mu.Unlock()
			err := PrepareUninstall(context.Background(), lookup(env), parent)
			if (err == nil) != (mode == "verified") {
				t.Fatalf("result: %v", err)
			}
			a.mu.Lock()
			got, attempts, pin := shown, writes, root[stateKey]
			a.mu.Unlock()
			a.check(t, 1, -1, "other", "preserved")
			switch mode {
			case "verified", "popup-busy":
				if got != "verified" || attempts == 0 || pin != "" {
					t.Fatalf("display=%q attempted=%d pin=%q", got, attempts, pin)
				}
				if mode == "popup-busy" && !strings.Contains(err.Error(), "popup could not be confirmed") {
					t.Fatal(err)
				}
				recheck := map[string]string{"HERDR_SOCKET_PATH": b.Socket}
				for key, value := range paneEnv {
					recheck[key] = value.(string)
				}
				if !cleanupReadback(lookup(recheck)) {
					t.Fatal("clean readback not recognized")
				}
				a.mu.Lock()
				root[stateKey] = "6:pinned"
				a.mu.Unlock()
				if cleanupReadback(lookup(recheck)) {
					t.Fatal("late write accepted as clean")
				}
			case "partial":
				if got != "unconfirmed" || attempts != 2 || pin == "" {
					t.Fatalf("display=%q attempted=%d pin=%q", got, attempts, pin)
				}
			case "collision":
				if got != "failed" || attempts != 0 || pin == "" {
					t.Fatalf("display=%q attempted=%d pin=%q", got, attempts, pin)
				}
			default:
				if got != "" || attempts != 0 || pin == "" {
					t.Fatalf("display=%q attempted=%d pin=%q", got, attempts, pin)
				}
			}
		})
	}
}
