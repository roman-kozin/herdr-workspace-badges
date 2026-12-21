package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDoctorRejectsMixedActionContext(t *testing.T) {
	for _, key := range []string{"HERDR_PLUGIN_EVENT", "HERDR_PLUGIN_EVENT_JSON"} {
		t.Run(key, func(t *testing.T) {
			env := map[string]string{"HERDR_PLUGIN_ACTION_ID": "doctor", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`, key: ""}
			var out bytes.Buffer
			err := runDoctor(&out, func(k string) string { return env[k] }, func(k string) (string, bool) { v, ok := env[k]; return v, ok }, os.Getpid())
			if err == nil || err.Error() != "invalid Doctor action context" || out.Len() != 0 {
				t.Fatal("mixed context entered Doctor")
			}
		})
	}
}

func TestDoctorReport(t *testing.T) {
	for _, mode := range []string{"cli", "action", "wrong-peer", "rpc-error", "mismatch", "bad-config", "missing-config"} {
		t.Run(mode, func(t *testing.T) {
			base, err := filepath.EvalSymlinks("/tmp")
			if err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp(base, "wsb-doc-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			socket := filepath.Join(dir, "api")
			config := filepath.Join(dir, "private-config")
			var markers []string
			for i := 1; i <= 8; i++ {
				markers = append(markers, fmt.Sprintf(`"$wsb_%02d"`, i))
			}
			rows := "rows=[[" + strings.Join(markers, ",") + "]]\n"
			data := "[ui.sidebar.spaces]\n" + rows + "[ui.sidebar.agents]\n" + rows
			if mode == "bad-config" {
				data = "[private-invalid"
			}
			if mode != "missing-config" {
				if err := os.WriteFile(config, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			server, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			if err := os.Chmod(socket, 0600); err != nil {
				t.Fatal(err)
			}
			_ = server.SetDeadline(time.Now().Add(5 * time.Second))
			done := make(chan error, 1)
			go func() {
				n := 1
				if mode != "action" && mode != "wrong-peer" {
					n++
				}
				for i := 0; i < n; i++ {
					c, err := server.AcceptUnix()
					if err != nil {
						done <- err
						return
					}
					_ = c.SetDeadline(time.Now().Add(5 * time.Second))
					var req struct{ ID, Method string }
					err = json.NewDecoder(c).Decode(&req)
					if mode == "wrong-peer" || n == 2 && i == 0 {
						c.Close()
						if err != io.EOF {
							done <- fmt.Errorf("expected credential-only connection")
							return
						}
						continue
					}
					if err != nil || req.Method != "session.snapshot" {
						c.Close()
						done <- errors.New("unexpected request")
						return
					}
					version, protocol := "0.9.5", 22
					if mode == "mismatch" {
						version, protocol = "0.9.6", 23
					}
					reply := map[string]any{"id": req.ID, "result": map[string]any{"type": "session_snapshot", "snapshot": map[string]any{
						"version": version, "protocol": protocol, "workspaces": []any{}, "panes": []any{}, "tabs": []any{},
					}}}
					if mode == "rpc-error" {
						delete(reply, "result")
						reply["error"] = map[string]string{"code": "private-code", "message": "private-rpc"}
					}
					err = json.NewEncoder(c).Encode(reply)
					c.Close()
					if err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()
			env := map[string]string{"HERDR_SOCKET_PATH": socket}
			parent := 0
			if mode == "action" || mode == "wrong-peer" {
				env["HERDR_PLUGIN_ACTION_ID"] = "doctor"
				env["HERDR_PLUGIN_CONTEXT_JSON"] = `{"correlation_id":"private-action"}`
				parent = os.Getpid()
			}
			if mode == "wrong-peer" {
				parent++
			}
			var out bytes.Buffer
			err = runDoctor(&out, func(k string) string { return env[k] }, func(k string) (string, bool) { return config, k == "HERDR_CONFIG_PATH" }, parent)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			want := 2
			if mode != "cli" && mode != "action" {
				if !errors.Is(err, errDoctorFindings) {
					t.Fatal(err)
				}
				want--
			} else if err != nil {
				t.Fatal(err)
			}
			report := out.String()
			if mode == "mismatch" && !strings.Contains(report, "UNCHECKED: unsupported Herdr API protocol: expected 22, got 23; update the plugin\n") {
				t.Fatal(report)
			}
			if strings.Contains(report, "private-") || strings.Contains(report, dir) || strings.Count(report, "OK:") != want {
				t.Fatalf("unexpected report: %q", report)
			}
			entries, err := os.ReadDir(dir)
			count := 2
			if mode == "missing-config" {
				count--
			}
			if err != nil || len(entries) != count {
				t.Fatal("unexpected file after Doctor", err)
			}
			if mode != "missing-config" {
				b, err := os.ReadFile(config)
				if err != nil || string(b) != data {
					t.Fatal("changed config", err)
				}
			}
		})
	}
}
