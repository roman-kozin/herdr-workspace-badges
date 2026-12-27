package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDispatch(t *testing.T) {
	const usage = "expected a Herdr hook, Refresh/Clear action, doctor, clear [--all], or reset"
	for _, tc := range []struct {
		name string
		argv []string
		env  map[string]string
		want string
	}{
		{"hook", []string{"badges"}, nil, "invalid hook context"},
		{"unknown", []string{"badges", "private"}, nil, usage},
		{"extra", []string{"badges", "refresh", "private"}, nil, usage},
		{"extra clear", []string{"badges", "clear", "--all", "private"}, nil, usage},
		{"extra doctor", []string{"badges", "doctor", "--all"}, nil, usage},
		{"extra badge change", []string{"badges", "change-badge", "other-space"}, nil, usage},
		{"extra picker", []string{"badges", "badge-picker", "other-space"}, nil, usage},
		{"manual badge change", []string{"badges", "change-badge"}, nil, "invalid hook context"},
		{"manual picker", []string{"badges", "badge-picker"}, nil, "invalid hook context"},
		{"reset yes", []string{"badges", "reset", "--yes"}, nil, usage},
		{"reset help", []string{"badges", "reset", "--help"}, nil, usage},
		{"reset plugin", []string{"badges", "reset"}, map[string]string{"HERDR_PLUGIN_STATE_DIR": "private"}, "Reset is a manual command, not a plugin invocation"},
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
		{"ambiguous action", []string{"badges", "refresh"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"first","correlation_id":"second"}`}, "invalid Refresh action context"},
		{"mixed action", []string{"badges", "refresh"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`, "HERDR_PLUGIN_EVENT_JSON": `{}`}, "invalid Refresh action context"},
		{"no socket", []string{"badges", "refresh"}, map[string]string{"HERDR_PLUGIN_ACTION_ID": "refresh", "HERDR_PLUGIN_CONTEXT_JSON": `{"correlation_id":"request"}`}, "unsafe, changed or disconnected API endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run(tc.argv, func(k string) string {
				if tc.want == usage {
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

func TestResetInput(t *testing.T) {
	for _, input := range []string{"RESET\n", "RESET\r\n", "RESET", "", "reset\n", " RESET\n", "RESET \n", "no\n", strings.Repeat("X", 64) + "\n"} {
		want := input == "RESET\n" || input == "RESET\r\n"
		if err := resetConfirmation(strings.NewReader(input)); (err == nil) != want {
			t.Errorf("input %q: %v", input, err)
		}
	}
	for _, tty := range []bool{false, true} {
		var out strings.Builder
		err := runReset(strings.NewReader("RESET\n"), &out, func() bool { return tty }, "not-an-absolute-socket")
		want := "Reset requires a terminal"
		if tty {
			want = "unsafe, changed or disconnected API endpoint"
		}
		if err == nil || !strings.HasPrefix(err.Error(), want) || out.Len() != 0 {
			t.Fatalf("tty=%t: err=%v output=%q", tty, err, out.String())
		}
	}
}

func TestResetPipeExec(t *testing.T) {
	if os.Getenv("WSB_RESET_PIPE_CHILD") == "1" {
		os.Args = []string{"herdr-workspace-badges", "reset"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestResetPipeExec$")
	cmd.Env = []string{"WSB_RESET_PIPE_CHILD=1", "HERDR_SOCKET_PATH=invalid"}
	cmd.Stdin = strings.NewReader("RESET\n")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || stdout.Len() != 0 || stderr.String() != "badges: Reset requires a terminal on stdin; no metadata written\n" {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}

func TestClearActionCallsRealOperation(t *testing.T) {
	for _, mode := range []string{"action", "cli", "cli-all"} {
		t.Run(mode, func(t *testing.T) { clearEntryTest(t, mode, "0.9.5", 22) })
	}
}

func TestClearCLICompatibility(t *testing.T) {
	if os.Getenv("WSB_COMPAT_CLI_CHILD") == "1" {
		os.Args = []string{"herdr-workspace-badges", "clear"}
		main()
		return
	}
	t.Run("same protocol", func(t *testing.T) { clearEntryTest(t, "exec", "0.9.6", 22) })
	t.Run("unsupported protocol", func(t *testing.T) { clearEntryTest(t, "exec", "0.9.6", 23) })
}

func clearEntryTest(t *testing.T, mode, version string, protocol int) {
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
				"version": version, "protocol": protocol,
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
	if mode == "exec" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestClearCLICompatibility$")
		cmd.Env = []string{"WSB_COMPAT_CLI_CHILD=1", "HERDR_SOCKET_PATH=" + path}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err := cmd.Run()
		if protocol == 22 {
			if err != nil || stderr.Len() != 0 {
				t.Fatalf("err=%v stderr=%q", err, stderr.String())
			}
		} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || stderr.String() != "badges: snapshot: unsupported Herdr API protocol: expected 22, got 23; update the plugin\n" {
			t.Fatalf("err=%v stderr=%q", err, stderr.String())
		}
	} else if err := run(argv, func(k string) string { return env[k] }, parent); err != nil {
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
