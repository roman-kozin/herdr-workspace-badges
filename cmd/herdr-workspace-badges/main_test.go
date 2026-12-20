package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDispatch(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		env  map[string]string
		want string
	}{
		{"hook", []string{"badges"}, nil, "invalid hook context"},
		{"unknown", []string{"badges", "private"}, nil, "expected a Herdr hook, Refresh/Clear action, doctor, or clear [--all]"},
		{"extra", []string{"badges", "refresh", "private"}, nil, "expected a Herdr hook, Refresh/Clear action, doctor, or clear [--all]"},
		{"extra clear", []string{"badges", "clear", "--all", "private"}, nil, "expected a Herdr hook, Refresh/Clear action, doctor, or clear [--all]"},
		{"extra doctor", []string{"badges", "doctor", "--all"}, nil, "expected a Herdr hook, Refresh/Clear action, doctor, or clear [--all]"},
		{"doctor wrong action", []string{"badges", "doctor"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "clear"}, "invalid Doctor action context"},
		{"doctor event context", []string{"badges", "doctor"}, map[string]string{"HERDR_PLUGIN_EVENT_JSON": "private"}, "invalid Doctor action context"},
		{"manual all no socket", []string{"badges", "clear", "--all"}, nil, "unsafe, changed or disconnected API endpoint"},
		{"action all", []string{"badges", "clear", "--all"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "clear"}, "invalid Clear action context"},
		{"hook cannot become manual", []string{"badges", "clear"}, map[string]string{"HERDR_PLUGIN_EVENT_JSON": "broken"}, "invalid Clear action context"},
		{"partial plugin context", []string{"badges", "clear"}, map[string]string{"HERDR_PLUGIN_STATE_DIR": "private"}, "invalid Clear action context"},
		{"clear without context", []string{"badges", "clear"}, nil, "unsafe, changed or disconnected API endpoint"},
		{"wrong action", []string{"badges", "clear"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`}, "invalid Clear action context"},
		{"clear no socket", []string{"badges", "clear"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "clear", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`}, "unsafe, changed or disconnected API endpoint"},
		{"no action", []string{"badges", "refresh"}, nil, "invalid Refresh action context"},
		{"malformed", []string{"badges", "refresh"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": "private"}, "invalid Refresh action context"},
		{"no socket", []string{"badges", "refresh"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`}, "unsafe, changed or disconnected API endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(tc.argv, func(k string) string {
				if tc.name == "unknown" || tc.name == "extra" || tc.name == "extra clear" || tc.name == "extra doctor" {
					t.Fatal("unexpected environment read")
				}
				return tc.env[k]
			}, os.Getpid())
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestClearActionCallsRealOperation(t *testing.T) {
	for _, mode := range []string{"action", "cli", "cli-all"} {
		t.Run(mode, func(t *testing.T) { clearEntryTest(t, mode) })
	}
}

func clearEntryTest(t *testing.T, mode string) {
	base, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	// Use a short physical path even when Go's temporary test directory is long.
	short, err := os.MkdirTemp(base, "wsb-cli-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	path := filepath.Join(short, "api")
	srv, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	_ = srv.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan error, 1)
	go func() {
		var conn *net.UnixConn
		var request struct{ ID, Method string }
		for {
			conn, err = srv.AcceptUnix()
			if err != nil {
				done <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			if err := json.NewDecoder(conn).Decode(&request); err == nil {
				break
			}
			conn.Close() // CLI's credential-only connection sends no RPC.
		}
		defer conn.Close()
		if request.Method != "session.snapshot" {
			t.Error("unexpected mutation")
		}
		done <- json.NewEncoder(conn).Encode(map[string]any{"id": request.ID, "result": map[string]any{
			"type": "session_snapshot", "snapshot": map[string]any{
				"version": "0.9.5", "protocol": 22,
				"workspaces": []any{}, "panes": []any{}, "tabs": []any{},
			},
		}})
	}()
	env := map[string]string{"HERDR_PLUGIN_ACTION_ID": "clear", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`,
		"HERDR_SOCKET_PATH": path, "HERDR_PLUGIN_STATE_DIR": short}
	argv, parent := []string{"badges", "clear"}, os.Getpid()
	if mode != "action" {
		env = map[string]string{"HERDR_SOCKET_PATH": path}
		parent++ // CLI must discover its peer, not require its shell's PID.
	}
	if mode == "cli-all" {
		argv = append(argv, "--all")
	}
	if err := run(argv, func(k string) string { return env[k] }, parent); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRefreshVerifiesPeerBeforeRPC(t *testing.T) {
	base, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "wsb-cli-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "api")
	srv, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	_ = srv.SetDeadline(time.Now().Add(5 * time.Second))
	env := map[string]string{
		"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`,
		"HERDR_SOCKET_PATH": path, "HERDR_PLUGIN_STATE_DIR": dir,
	}
	requests := make(chan string, 1)
	go func() {
		conn, err := srv.AcceptUnix()
		if err != nil {
			requests <- "accept failed"
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		line, _ := bufio.NewReader(conn).ReadString('\n')
		requests <- line
	}()
	err = run([]string{"badges", "refresh"}, func(k string) string { return env[k] }, os.Getpid()+1)
	if err == nil || err.Error() != "snapshot: unsafe, changed or disconnected API endpoint" {
		t.Fatalf("unexpected result: %v", err)
	}
	if req := <-requests; req != "" {
		t.Fatal("unexpected request or accept failure on mismatched peer")
	}
}
