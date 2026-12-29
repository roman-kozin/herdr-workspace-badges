package setup

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestConfigPathSelectedInputMustBeAbsoluteAndClean(t *testing.T) {
	for _, key := range []string{"HERDR_CONFIG_PATH", "XDG_CONFIG_HOME", "HOME"} {
		for _, bad := range []string{"relative", "/tmp/a/../b", "/tmp//double", "/tmp/trailing/"} {
			t.Run(key+bad, func(t *testing.T) {
				env := map[string]string{"HOME": "/fallback", key: bad}
				lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
				if _, err := ConfigPath(lookup); !errors.Is(err, ErrUnsafePath) {
					t.Fatalf("expected refusal instead of fallback: %v", err)
				}
			})
		}
	}
}

func TestConfigAliasPhysicalBinding(t *testing.T) {
	for _, when := range []string{"stable", "before apply", "after publish"} {
		t.Run(when, func(t *testing.T) {
			root := t.TempDir()
			a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
			for _, p := range []string{a, b} {
				if err := os.Mkdir(p, 0700); err != nil {
					t.Fatal(err)
				}
			}
			alias := filepath.Join(root, "alias")
			if err := os.Symlink(a, alias); err != nil {
				t.Fatal(err)
			}
			retarget := func() {
				if err := os.Remove(alias); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(b, alias); err != nil {
					t.Fatal(err)
				}
			}
			original := fixtureConfig(t)
			for _, p := range []string{a, b} {
				writeFile(t, filepath.Join(p, "config.toml"), original, 0600)
			}
			target, err := ResolveConfig(filepath.Join(alias, "config.toml"))
			if err != nil {
				t.Fatal(err)
			}
			ops := RealOps()
			data, info, err := target.Read(ops)
			if err != nil {
				t.Fatal(err)
			}
			ops.Validate = func(path string, _ []byte) error {
				if filepath.Dir(path) != target.dirs[0].path {
					t.Fatalf("validated via alias: %q", path)
				}
				if when == "after publish" && path == target.path {
					retarget()
				}
				return nil
			}
			if when == "before apply" {
				retarget()
			}
			_, err = target.Apply(info, data, ops, ModeResetup)
			if when == "stable" && err != nil || when != "stable" && !errors.Is(err, ErrGuardLost) {
				t.Fatalf("apply: %v", err)
			}
			got, readErr := os.ReadFile(filepath.Join(b, "config.toml"))
			if readErr != nil || !bytes.Equal(got, original) {
				t.Fatalf("changed alias destination: %v", readErr)
			}
			backups, _ := filepath.Glob(filepath.Join(a, "*.wsb-backup-*"))
			if (len(backups) == 1) != (when == "after publish") {
				t.Fatalf("backups = %q", backups)
			}
		})
	}
}

func TestConfigPhysicalParentReplacementStopsMutation(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "owned")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0600)
	ops := RealOps()
	ops.Fsync = func(f *os.File) error {
		if err := os.Rename(parent, parent+"-old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(parent, 0700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, []byte("# other parent\n"), 0600)
		return f.Sync()
	}
	ops.Rename = func(string, string) error { t.Fatal("published after parent replacement"); return nil }
	ops.Remove = func(string) error { t.Fatal("unlinked after parent replacement"); return nil }
	if _, err := applyFixture(t, path, data, ops); !errors.Is(err, ErrGuardLost) {
		t.Fatalf("parent replacement ignored: %v", err)
	}
	for p, want := range map[string][]byte{path: []byte("# other parent\n"), filepath.Join(parent+"-old", "config.toml"): data} {
		got, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("target %q changed: %v", p, err)
		}
	}
}

func TestConfigPhysicalChainPolicy(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0700)
	if err := os.Chmod(root, 0777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "owned")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "config.toml")
	if _, err := ResolveConfig(path); err != nil {
		t.Fatalf("sticky ancestor with private parent: %v", err)
	}
	if _, err := ResolveConfig(filepath.Join(root, "config.toml")); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("shared lock directory accepted: %v", err)
	}
	if err := os.Chmod(root, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveConfig(path); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("writable non-sticky ancestor accepted: %v", err)
	}
}

func TestLostLockStopsFurtherMutations(t *testing.T) {
	for _, when := range []string{"before publish", "inside rename", "post validator", "no-op", "rollback rename", "inside backup removal"} {
		t.Run(when, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			lock := filepath.Join(dir, "wsb-setup.lock")
			data := fixtureConfig(t)
			if when == "no-op" {
				data = []byte(standard)
			}
			writeFile(t, path, data, 0600)
			lost := false
			replace := func() {
				if err := os.Rename(lock, lock+"-old"); err != nil {
					t.Fatal(err)
				}
				writeFile(t, lock, nil, 0600)
				lost = true
			}
			ops := RealOps()
			ops.Validate = func(p string, _ []byte) error {
				published := filepath.Base(p) == filepath.Base(path)
				if when == "before publish" && !published || (when == "post validator" || when == "no-op") && published {
					replace()
				}
				if when == "rollback rename" && published {
					return ErrInvalidTOML
				}
				return nil
			}
			ops.Rename = func(from, to string) error {
				if lost {
					t.Fatal("rename after loss")
				}
				if err := os.Rename(from, to); err != nil {
					return err
				}
				if when == "inside rename" || when == "rollback rename" && strings.Contains(from, ".wsb-rollback-") {
					replace()
				}
				return nil
			}
			ops.Remove = func(p string) error {
				if lost {
					t.Fatal("remove after loss")
				}
				if err := os.Remove(p); err != nil {
					return err
				}
				if when == "inside backup removal" && strings.Contains(p, ".wsb-backup-") {
					replace()
				}
				return nil
			}
			_, err := applyFixture(t, path, data, ops)
			if !lost || !errors.Is(err, ErrGuardLost) {
				t.Fatalf("lock loss ignored: %v", err)
			}
			got, readErr := os.ReadFile(path)
			unchanged := when == "no-op" || when == "before publish" || when == "rollback rename"
			if readErr != nil || bytes.Equal(got, data) != unchanged {
				t.Fatalf("unexpected target after lock loss: %v", readErr)
			}
			backups, _ := filepath.Glob(filepath.Join(dir, "*.wsb-backup-*"))
			if want := when == "inside rename" || when == "post validator" || when == "rollback rename"; (len(backups) == 1) != want {
				t.Fatalf("backups = %q", backups)
			}
			if when == "inside backup removal" && !strings.Contains(err.Error(), "may be missing or changed") {
				t.Fatalf("backup outcome not qualified: %v", err)
			}
			for _, p := range backups {
				saved, err := os.ReadFile(p)
				info, statErr := os.Lstat(p)
				if err != nil || statErr != nil || info.Mode() != 0600 || !bytes.Equal(saved, data) {
					t.Fatalf("backup not intact: %v, %v", err, statErr)
				}
			}
		})
	}
}

func TestPrepublishBackupReplacementNeverDeletesOrPublishes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	original := fixtureConfig(t)
	writeFile(t, path, original, 0600)
	var backup string
	ops := RealOps()
	sync := ops.SyncDir
	ops.SyncDir = func(d string) error {
		backups, err := filepath.Glob(filepath.Join(d, "*.wsb-backup-*"))
		if err != nil || len(backups) != 1 {
			t.Fatalf("missing staged backup: %v, %q", err, backups)
		}
		backup = backups[0]
		if err := os.Rename(backup, backup+"-old"); err != nil {
			t.Fatal(err)
		}
		writeFile(t, backup, []byte("# foreign replacement\n"), 0600)
		return sync(d)
	}
	ops.Rename = func(string, string) error { t.Fatal("published after backup replacement"); return nil }
	_, err := applyFixture(t, path, original, ops)
	if !errors.Is(err, ErrDrift) || !strings.Contains(err.Error(), "may be missing or changed") {
		t.Fatalf("backup replacement not diagnosed: %v", err)
	}
	for p, want := range map[string][]byte{path: original, backup: []byte("# foreign replacement\n"), backup + "-old": original} {
		got, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("entry %q changed: %v", p, err)
		}
	}
}

func TestCreateStageRejectionNeverLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	ops := RealOps()
	ops.Validate = func(p string, _ []byte) error {
		if !strings.HasPrefix(filepath.Base(p), ".wsb-create-") {
			t.Fatalf("not a staged file: %q", p)
		}
		return ErrInvalidTOML
	}
	ops.Link = func(string, string) error { t.Fatal("linked after rejected stage"); return nil }
	if _, err := ApplyCreate(path, []byte(standard), ops); !errors.Is(err, ErrInvalidTOML) {
		t.Fatalf("create: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("target exists or not inspectable: %v", err)
	}
}

func TestBoundedConfigReadAndRender(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	pad := func(base []byte, size int) []byte {
		return append(append(append([]byte(nil), base...), '#'), bytes.Repeat([]byte("x"), size-len(base)-1)...)
	}
	for _, n := range []int{configLimit, configLimit + 1} {
		writeFile(t, path, pad([]byte(standard), n), 0600)
		data, err := readConfig(path)
		if n == configLimit && (err != nil || len(data) != n) || n > configLimit && !errors.Is(err, ErrConfigSize) {
			t.Fatalf("read %d bytes: got %d, %v", n, len(data), err)
		}
		if n == configLimit {
			if candidate, _, err := Preview(data, ModeResetup); err != nil || !bytes.Equal(candidate, data) {
				t.Fatalf("exact-limit no-op: %v", err)
			}
		}
	}
	oversized := pad(StandardSkeleton(), configLimit)
	if _, _, err := Preview(oversized, ModeSetup); !errors.Is(err, ErrConfigSize) {
		t.Fatalf("oversized rendered output: %v", err)
	}
	ops := RealOps()
	ops.CreateTempIn = func(string, string) (*os.File, error) { t.Fatal("staged oversized create"); return nil, nil }
	if _, err := ApplyCreate(path, append(oversized, '\n'), ops); !errors.Is(err, ErrConfigSize) {
		t.Fatalf("oversized create input: %v", err)
	}
	remaining := bytes.NewReader([]byte("growth"))
	if _, err := readAtMost(io.MultiReader(bytes.NewReader(oversized), remaining)); !errors.Is(err, ErrConfigSize) || remaining.Len() != len("growth")-1 {
		t.Fatalf("growth detection consumed more than one extra byte: remaining=%d, err=%v", remaining.Len(), err)
	}
}

func TestReadRejectsUnsafeEntriesAndOpenDrift(t *testing.T) {
	for _, kind := range []string{"fifo", "mode", "symlink", "replaced after open", "fifo at open", "grown before read"} {
		t.Run(kind, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			writeFile(t, path, []byte("# test"), 0600)
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			rename := func() {
				if err := os.Rename(path, path+"-old"); err != nil {
					t.Fatal(err)
				}
			}
			mkfifo := func() {
				rename()
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			}
			want := ErrUnsafePath
			switch kind {
			case "fifo":
				mkfifo()
				_, err = readConfig(path)
			case "mode":
				if err := os.Chmod(path, 0660); err != nil {
					t.Fatal(err)
				}
				_, err = readConfig(path)
			case "symlink":
				rename()
				if err := os.Symlink(path+"-old", path); err != nil {
					t.Fatal(err)
				}
				_, err = readConfig(path)
			case "fifo at open":
				want = ErrDrift
				_, err = readBounded(path, before, func(path string) (*os.File, error) {
					mkfifo()
					return openConfig(path)
				})
			case "replaced after open":
				want = ErrDrift
				_, err = readBounded(path, before, func(path string) (*os.File, error) {
					f, err := openConfig(path)
					rename()
					writeFile(t, path, []byte("# test"), 0600)
					return f, err
				})
			case "grown before read":
				want = ErrConfigSize
				_, err = readBounded(path, before, func(path string) (*os.File, error) {
					if err := os.Truncate(path, configLimit+1); err != nil {
						t.Fatal(err)
					}
					return openConfig(path)
				})
			}
			if !errors.Is(err, want) {
				t.Fatalf("wanted %v, got %v", want, err)
			}
		})
	}
}
