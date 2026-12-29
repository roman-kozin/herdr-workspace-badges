package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

type setupYes func()

func (yes setupYes) Read(p []byte) (int, error) {
	yes()
	return copy(p, "YES\n"), nil
}

func serveSetupSnapshots(t *testing.T, path string, protocol *atomic.Int32) *atomic.Int32 {
	t.Helper()
	srv, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetUnlinkOnClose(false)
	count := new(atomic.Int32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := srv.AcceptUnix()
			if err != nil {
				return
			}
			_ = c.SetDeadline(time.Now().Add(4 * time.Second))
			var req struct{ ID, Method string }
			if json.NewDecoder(c).Decode(&req) == nil {
				count.Add(1)
				if req.Method != "session.snapshot" {
					t.Errorf("unexpected RPC: %s", req.Method)
				}
				_, _ = fmt.Fprintf(c, `{"id":%q,"result":{"type":"session_snapshot","snapshot":{"version":"0.9.6","protocol":%d,"workspaces":[],"panes":[],"tabs":[]}}}`+"\n", req.ID, protocol.Load())
			}
			_ = c.Close()
		}
	}()
	t.Cleanup(func() { _ = srv.Close(); <-done })
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestSetupCLIFakeSocket(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		noop       bool
		calls      int32
	}{
		{"write", "", false, 3},
		{"no-op", "", true, 3},
		{"config drift", "config changed after preview", false, 2},
		{"no-op config drift", "config changed after preview", true, 2},
		{"config identity drift", "config changed after preview", true, 2},
		{"endpoint drift", "setup re-preflight failed", false, 1},
		{"endpoint drift before Refresh", "config unchanged but session refresh failed", true, 2},
		{"protocol before YES", `setup preflight failed; no config written: "unsupported`, false, 1},
		{"protocol after YES", `setup re-preflight failed; no config written: "unsupported`, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks("/tmp")
			if err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp(base, "wsb-setup-cli-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "api")
			var protocol atomic.Int32
			protocol.Store(22)
			if tc.name == "protocol before YES" {
				protocol.Store(23)
			}
			rpcs := serveSetupSnapshots(t, socket, &protocol)
			env := fixtureEnv(t, socket)
			path := env("HERDR_CONFIG_PATH")
			original := setup.StandardSkeleton()
			if tc.noop {
				original = fixtureConfigData()
			}
			store := func(b []byte) {
				if err := os.WriteFile(path, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			store(original)
			want := original
			if tc.want == "" {
				want, _, err = setup.Preview(original, setup.ModeSetup)
				if err != nil {
					t.Fatal(err)
				}
			}
			yesRead := false
			var replacement *atomic.Int32
			replaceSocket := func() {
				if err := os.Rename(socket, socket+"-old"); err != nil {
					t.Fatal(err)
				}
				replacement = serveSetupSnapshots(t, socket, &protocol)
			}
			ops := setup.RealOps()
			switch tc.name {
			case "no-op config drift":
				ops.Validate = func(_ string, data []byte) error {
					want = append([]byte("# changed during validation\n"), original...)
					store(want)
					return setup.ValidateCandidate(data)
				}
			case "config identity drift":
				ops.Validate = func(_ string, data []byte) error {
					if err := os.Rename(path, path+"-old"); err != nil {
						t.Fatal(err)
					}
					store(original)
					return setup.ValidateCandidate(data)
				}
			case "endpoint drift before Refresh":
				ops.Validate = func(_ string, data []byte) error {
					replaceSocket()
					return setup.ValidateCandidate(data)
				}
			}
			var out strings.Builder
			err = runWithConfigIO([]string{"badges", "setup"}, env, os.Getppid(), setupYes(func() {
				yesRead = true
				if rpcs.Load() != 1 {
					t.Fatal("YES read before first snapshot")
				}
				switch tc.name {
				case "config drift":
					want = append([]byte("# changed during confirmation\n"), original...)
					store(want)
				case "endpoint drift":
					replaceSocket()
				case "protocol after YES":
					protocol.Store(23)
				}
			}), &out, func() bool { return true }, func() (setup.Ops, error) { return ops, nil })
			if tc.want == "" {
				if err != nil || !strings.Contains(out.String(), "session refreshed") || strings.Contains(out.String(), "no changes needed") != tc.noop {
					t.Fatalf("err=%v output=%s", err, &out)
				}
			} else if tc.name == "config drift" {
				// check_setup.py compares the exact error line emitted by main.
				const wantStderr = "badges: config changed after preview; run setup again\n"
				if got := fmt.Sprintln("badges:", err); got != wantStderr {
					t.Fatalf("stderr = %q, want %q", got, wantStderr)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			wantYes := !tc.noop && tc.name != "protocol before YES"
			if yesRead != wantYes || rpcs.Load() != tc.calls || replacement != nil && replacement.Load() != 0 {
				t.Fatalf("YES read=%v snapshots=%d", yesRead, rpcs.Load())
			}
			if gotPrompt := strings.Contains(out.String(), "Type YES to apply"); gotPrompt != wantYes {
				t.Fatalf("prompt=%v, want %v; output=%s", gotPrompt, wantYes, &out)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != string(want) {
				t.Fatalf("unexpected config after command: %v\n%s", err, got)
			}
			lock := filepath.Join(filepath.Dir(path), "wsb-setup.lock")
			if tc.name == "endpoint drift" || strings.HasPrefix(tc.name, "protocol") {
				if _, err := os.Lstat(lock); !os.IsNotExist(err) {
					t.Fatalf("unexpected config lock: %v", err)
				}
			} else if tc.noop {
				if info, err := os.Lstat(lock); err != nil || info.Size() != 0 || info.Mode() != 0600 {
					t.Fatalf("invalid no-op config lock: %v, %v", info, err)
				}
			}
		})
	}
}
