package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestClearCLIActualModes(t *testing.T) {
	for _, all := range []bool{false, true} {
		a, other := clearFixture(), clearFixture()
		env, otherEnv := a.serve(t), other.serve(t)
		for range 2 {
			if err := ClearCLI(context.Background(), env["HERDR_SOCKET_PATH"], all); err != nil {
				t.Fatal(err)
			}
		}
		want := "1:pinned"
		if all {
			want = ""
		}
		a.check(t, 0, -1, stateKey, want)
		a.check(t, 0, 1, "wsb_01", "")
		a.check(t, 0, 1, "foreign", "pane")
		other.check(t, 0, 1, "wsb_01", "■")
		refreshJournal(t, other)
		// The target's own lock blocks every writer, independent of plugin state.
		held, err := lock(context.Background(), filepath.Dir(env["HERDR_SOCKET_PATH"]), env["HERDR_SOCKET_PATH"])
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if err := ClearCLI(ctx, env["HERDR_SOCKET_PATH"], true); err == nil {
			t.Fatal("CLI bypassed shared lock")
		}
		cancel()
		env["HERDR_PLUGIN_STATE_DIR"] = otherEnv["HERDR_PLUGIN_STATE_DIR"]
		ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
		if err := Refresh(ctx, env["HERDR_SOCKET_PATH"], os.Getpid()); err == nil {
			t.Fatal("Action bypassed shared lock")
		}
		cancel()
		if err := startup(env); err == nil {
			t.Fatal("hook bypassed shared lock")
		}
		held.Close()
		if err := ClearCLI(context.Background(), env["HERDR_SOCKET_PATH"], true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLockRefusesUnsafeFiles(t *testing.T) {
	for _, mode := range []string{"symlink", "hardlink", "nonempty", "permissions", "directory", "fifo", "directory-write"} {
		t.Run(mode, func(t *testing.T) {
			a := &testAPI{ws: []obj{}, ps: []obj{}}
			env := a.serve(t)
			socket := env["HERDR_SOCKET_PATH"]
			dir := filepath.Dir(socket)
			held, err := lock(context.Background(), dir, socket)
			if err != nil {
				t.Fatal(err)
			}
			path := held.Name()
			held.Close()
			switch mode {
			case "symlink":
				os.Remove(path)
				err = os.Symlink(socket, path)
			case "hardlink":
				err = os.Link(path, path+".link")
			case "nonempty":
				err = os.WriteFile(path, []byte("keep"), 0600)
			case "permissions":
				err = os.Chmod(path, 0644)
			case "directory":
				os.Remove(path)
				err = os.Mkdir(path, 0700)
			case "fifo":
				os.Remove(path)
				err = syscall.Mkfifo(path, 0600)
			case "directory-write":
				err = os.Chmod(dir, 0777)
				defer os.Chmod(dir, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := lock(context.Background(), dir, socket); err == nil {
				t.Fatal("accepted unsafe lock")
			}
			if mode == "nonempty" {
				b, _ := os.ReadFile(path)
				if string(b) != "keep" {
					t.Fatal("destroyed existing file")
				}
			}
			refreshJournal(t, a)
		})
	}
}

func TestLockReplacementAndRelease(t *testing.T) {
	a := &testAPI{ws: []obj{}, ps: []obj{}}
	env := a.serve(t)
	socket := env["HERDR_SOCKET_PATH"]
	dir := filepath.Dir(socket)
	held, err := lock(context.Background(), dir, socket)
	if err != nil {
		t.Fatal(err)
	}
	name := held.Name()
	info, _ := held.Stat()
	if err := os.Rename(name, name+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if held.valid() {
		t.Fatal("replacement not detected")
	}
	replacement, err := lock(context.Background(), dir, socket)
	if err != nil {
		t.Fatal(err)
	}
	held.Close() // Close the original descriptor, never unlink/unlock the replacement.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := lock(ctx, dir, socket); err == nil {
		t.Fatal("released replacement lock")
	}
	replacement.Close()
	again, err := lock(context.Background(), dir, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if os.SameFile(info, mustStat(t, again.File)) {
		t.Fatal("test did not replace inode")
	}
}

func mustStat(t *testing.T, f *os.File) os.FileInfo {
	t.Helper()
	s, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCLIPinsEndpointAndLock(t *testing.T) {
	for _, mode := range []string{"socket", "lock", "permissions"} {
		t.Run(mode, func(t *testing.T) {
			a := clearFixture()
			env := a.serve(t)
			path := env["HERDR_SOCKET_PATH"]
			a.mu.Lock()
			a.intercept = func(a *testAPI, method string, _ obj) (any, bool) {
				if a.calls == 1 {
					switch mode {
					case "socket":
						if err := os.Rename(path, path+".old"); err != nil {
							t.Error(err)
						}
					case "permissions":
						if err := os.Chmod(path, 0666); err != nil {
							t.Error(err)
						}
					case "lock":
						files, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "wsb-*.lock"))
						if len(files) != 1 {
							t.Error("missing shared lock")
						} else if err := os.Remove(files[0]); err != nil {
							t.Error(err)
						}
					}
				}
				return nil, false
			}
			a.mu.Unlock()
			if err := ClearCLI(context.Background(), path, true); err == nil {
				t.Fatal("accepted changed endpoint or lock")
			}
			refreshJournal(t, a)
		})
	}
}

func TestEndpointFailureCannotResume(t *testing.T) {
	a := &testAPI{ws: []obj{}, ps: []obj{}}
	env := a.serve(t)
	path := env["HERDR_SOCKET_PATH"]
	e, err := localEndpoint(path, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := e.connect(ctx, true)
	if err != nil || e.parent != os.Getpid() {
		t.Fatalf("OS peer discovery failed: %v", err)
	}
	conn.Close()
	e.parent++
	if _, err := e.snapshot(ctx); !errors.Is(err, errEndpoint) {
		t.Fatalf("got %v", err)
	}
	e.parent = os.Getpid()
	if _, err := e.snapshot(ctx); !errors.Is(err, errEndpoint) {
		t.Fatal("resumed failed operation")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != 0 {
		t.Fatal("sent a request to unconfirmed peer")
	}
}

func TestCLIRefusesSocketPaths(t *testing.T) {
	for _, mode := range []string{"relative", "symlink", "hardlink", "ancestor-symlink", "permissions", "missing", "regular"} {
		t.Run(mode, func(t *testing.T) {
			a := &testAPI{ws: []obj{}, ps: []obj{}}
			env := a.serve(t)
			path := env["HERDR_SOCKET_PATH"]
			switch mode {
			case "relative":
				path = "api.sock"
			case "symlink":
				alias := path + ".alias"
				if err := os.Symlink(path, alias); err != nil {
					t.Fatal(err)
				}
				path = alias
			case "hardlink":
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			case "ancestor-symlink":
				dir := filepath.Dir(path)
				if err := os.Symlink(dir, dir+"-alias"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Remove(dir + "-alias") })
				path = filepath.Join(dir+"-alias", filepath.Base(path))
			case "permissions":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "missing":
				path += ".missing"
			case "regular":
				path += ".file"
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := ClearCLI(context.Background(), path, true); !errors.Is(err, errEndpoint) {
				t.Fatalf("got %v", err)
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.calls != 0 {
				t.Fatal("RPC on an unsafe path")
			}
		})
	}
}

type changedOwner struct {
	os.FileInfo
	stat syscall.Stat_t
}

func (f changedOwner) Sys() any { return &f.stat }

func TestOwnerBoundary(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stat := *info.Sys().(*syscall.Stat_t)
	stat.Uid = uint32(os.Geteuid()) + 1
	foreign := changedOwner{info, stat}
	if owned(foreign, false) {
		t.Fatal("accepted foreign owner")
	}
	stat.Uid = 0
	root := changedOwner{info, stat}
	if !owned(root, true) {
		t.Fatal("rejected root ancestor")
	}
}

func TestCLITimeoutStopsBeforePatches(t *testing.T) {
	a := clearFixture()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	a.intercept = func(_ *testAPI, method string, _ obj) (any, bool) {
		if method == "session.snapshot" {
			<-ctx.Done()
		}
		return nil, false
	}
	env := a.serve(t)
	if err := ClearCLI(ctx, env["HERDR_SOCKET_PATH"], true); err == nil {
		t.Fatal("accepted timeout")
	}
	refreshJournal(t, a)
}
