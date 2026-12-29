package setup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func equalBytes(a, b []byte) bool { return bytes.Equal(a, b) }

func fixtureConfig(t *testing.T) []byte {
	t.Helper()
	wrong := strings.Replace(markerRow("workspace"), fmt.Sprintf(`fg = "%s" }`, colors[0]), `fg = "#123123" }`, 1)
	spaces := wrong + `, ["branch", "git_status"]`
	agents := markerRow("machine", "workspace", "tab") + `, ["agent"]`
	return []byte(fmt.Sprintf("# leading comment preserved\n[theme]\nname = %q\n\n[ui.sidebar.spaces]\nrows = [%s]\n\n[ui.sidebar.agents]\nrows = [%s]\n\n[unrelated]\nkey = %q\n", "custom", spaces, agents, "value"))
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func Apply(path string, info os.FileInfo, data []byte, ops Ops, mode Mode) (Result, error) {
	target, err := ResolveConfig(path)
	if err != nil {
		return Result{}, err
	}
	return target.Apply(info, data, ops, mode)
}

func ApplyCreate(path string, data []byte, ops Ops) (Result, error) {
	target, err := ResolveConfig(path)
	if err != nil {
		return Result{}, err
	}
	return target.ApplyCreate(data, ops)
}

func applyFixture(t *testing.T, path string, data []byte, ops Ops) (Result, error) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return Apply(path, info, data, ops, ModeResetup)
}

func TestApplyRestylesPreservingCommentsModeAndIdempotence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0640)
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := applyFixture(t, path, data, RealOps())
	if err != nil {
		t.Fatal(err)
	}
	if result.NoOp {
		t.Fatal("expected a write")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(after)
	for _, want := range []string{"# leading comment preserved", "[theme]", `name = "custom"`, `"git_status"`, `"branch"`, `[unrelated]`, `key = "value"`, `fg = "` + colors[0] + `"`} {
		if !strings.Contains(text, want) {
			t.Errorf("lost %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "#123123") {
		t.Error("wrong fg survived")
	}
	info, _ := os.Lstat(path)
	if info.Mode().Perm() != before.Mode().Perm() {
		t.Fatalf("mode changed: %v", info.Mode())
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "wsb-backup") || strings.Contains(entry.Name(), "wsb-setup-") {
			t.Fatalf("residue left: %s", entry.Name())
		}
	}
	// Byte-level idempotence: re-applying changes nothing.
	again, err := applyFixture(t, path, after, RealOps())
	if err != nil {
		t.Fatal(err)
	}
	if !again.NoOp {
		t.Error("second apply was not a no-op")
	}
	got, _ := os.ReadFile(path)
	if string(got) != text {
		t.Error("no-op apply rewrote bytes")
	}
}

func TestApplyRefusalsLeaveZeroChanges(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, dir, path string, ops Ops) Ops
		want   error
	}{
		{"drift", func(t *testing.T, dir, path string, ops Ops) Ops {
			real := ops.ReadFile
			var calls int
			var mu sync.Mutex
			ops.ReadFile = func(p string) ([]byte, error) {
				mu.Lock()
				defer mu.Unlock()
				calls++
				data, err := real(p)
				if err == nil && calls == 2 {
					return append(append([]byte{}, data...), '\n'), nil
				}
				return data, err
			}
			return ops
		}, ErrDrift},
		{"busy lock", func(t *testing.T, dir, path string, ops Ops) Ops {
			fd, err := syscall.Open(filepath.Join(dir, "wsb-setup.lock"), syscall.O_CREAT|syscall.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { syscall.Close(fd) })
			if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			return ops
		}, ErrBusyLock},
		{"validator refuses candidate", func(t *testing.T, dir, path string, ops Ops) Ops {
			ops.Validate = func(string, []byte) error { return ErrInvalidTOML }
			return ops
		}, ErrInvalidTOML},
		{"enospc on temp", func(t *testing.T, dir, path string, ops Ops) Ops {
			ops.CreateTempIn = func(string, string) (*os.File, error) {
				return nil, &os.PathError{Op: "createtemp", Err: syscall.ENOSPC}
			}
			return ops
		}, syscall.ENOSPC},
		{"symlink target", func(t *testing.T, dir, path string, ops Ops) Ops {
			os.Remove(path)
			target := filepath.Join(dir, "real.toml")
			writeFile(t, target, fixtureConfig(t), 0600)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			return ops
		}, ErrUnsafePath},
		{"hardlinked target", func(t *testing.T, dir, path string, ops Ops) Ops {
			other := filepath.Join(dir, "alias.toml")
			if err := os.Link(path, other); err != nil {
				t.Skipf("hardlinks unavailable: %v", err)
			}
			return ops
		}, ErrUnsafePath},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			data := fixtureConfig(t)
			writeFile(t, path, data, 0600)
			ops := tc.mutate(t, dir, path, RealOps())
			_, err := applyFixture(t, path, data, ops)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want=%v", err, tc.want)
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil || string(got) != string(data) {
				t.Fatal("target changed on refusal")
			}
			if tc.name != "busy lock" {
				entries, _ := os.ReadDir(dir)
				for _, entry := range entries {
					name := entry.Name()
					if name != "config.toml" && name != "real.toml" && name != "alias.toml" && name != "wsb-setup.lock" {
						t.Fatalf("residue on refusal: %s", name)
					}
				}
			}
		})
	}
}

type fakeStatInfo struct{ stat syscall.Stat_t }

func (f fakeStatInfo) Name() string       { return "config.toml" }
func (f fakeStatInfo) Size() int64        { return 0 }
func (f fakeStatInfo) Mode() os.FileMode  { return 0600 }
func (f fakeStatInfo) ModTime() time.Time { return time.Time{} }
func (f fakeStatInfo) IsDir() bool        { return false }
func (f fakeStatInfo) Sys() any           { return &f.stat }

func TestApplyRejectsForeignOwner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0600)
	ops := RealOps()
	ops.Lstat = func(string) (os.FileInfo, error) {
		return fakeStatInfo{stat: syscall.Stat_t{Uid: uint32(os.Geteuid() + 1), Nlink: 1}}, nil
	}
	if _, err := applyFixture(t, path, data, ops); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("err=%v", err)
	}
}

func TestConfigLockRejectsUnsafeExistingEntries(t *testing.T) {
	for _, name := range []string{"mode", "nonempty", "hardlink", "symlink", "directory", "fifo"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			lockPath := filepath.Join(dir, "wsb-setup.lock")
			target := filepath.Join(dir, "unrelated")
			var err error
			switch name {
			case "mode":
				writeFile(t, lockPath, nil, 0640)
			case "nonempty":
				writeFile(t, lockPath, []byte("foreign"), 0600)
			case "hardlink":
				writeFile(t, target, nil, 0600)
				err = os.Link(target, lockPath)
			case "symlink":
				writeFile(t, target, nil, 0600)
				err = os.Symlink(target, lockPath)
			case "directory":
				err = os.Mkdir(lockPath, 0700)
			case "fifo":
				err = syscall.Mkfifo(lockPath, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(lockPath)
			if err != nil {
				t.Fatal(err)
			}
			parent, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if unlock, _, err := lockConfig(dir, parent, func() error { return nil }); err == nil {
				unlock()
				t.Fatal("accepted unsafe lock")
			}
			after, err := os.Lstat(lockPath)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() {
				t.Fatalf("unsafe lock was modified: %v", err)
			}
		})
	}
	if validConfigLock(fakeStatInfo{stat: syscall.Stat_t{Uid: uint32(os.Geteuid() + 1), Nlink: 1}}) {
		t.Fatal("accepted foreign owner")
	}
}

func TestConfigLockChecksPathIdentityAfterFlock(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "wsb-setup.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if !validConfigLockPath(file, dir, info) {
		t.Fatal("rejected valid acquired lock")
	}
	if err := os.Rename(path, path+"-old"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, nil, 0600)
	if validConfigLockPath(file, dir, info) {
		t.Fatal("accepted replacement of acquired lock")
	}
}

func validatorFlip(base func([]byte) error, failFrom int) func(string, []byte) error {
	var calls int
	var mu sync.Mutex
	return func(_ string, b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls >= failFrom {
			return errors.New("native validator rejected bytes")
		}
		return base(b)
	}
}

func TestApplyRollsBackOnFailedPublishValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0640)
	ops := RealOps()
	calls := 0
	ops.Validate = func(_ string, candidate []byte) error {
		calls++
		if calls == 1 {
			return ValidateCandidate(candidate)
		}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if strings.Contains(entry.Name(), "wsb-backup") {
				info, err := os.Lstat(filepath.Join(dir, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0600 {
					t.Fatalf("backup mode broadened before rollback: %v", info.Mode())
				}
			}
		}
		return errors.New("reject published candidate")
	}
	realRename := ops.Rename
	ops.Rename = func(oldpath, newpath string) error {
		if strings.Contains(oldpath, ".wsb-rollback-") {
			restoreInfo, err := os.Lstat(oldpath)
			if err != nil {
				t.Fatal(err)
			}
			if restoreInfo.Mode().Perm() != 0640 {
				t.Fatalf("restore mode=%v, want 0640", restoreInfo.Mode())
			}
			dirInfo, err := os.Lstat(filepath.Dir(oldpath))
			if err != nil {
				t.Fatal(err)
			}
			if dirInfo.Mode().Perm() != 0700 {
				t.Fatalf("rollback dir mode=%v, want 0700", dirInfo.Mode())
			}
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if strings.Contains(entry.Name(), "wsb-backup") {
					info, err := os.Lstat(filepath.Join(dir, entry.Name()))
					if err != nil {
						t.Fatal(err)
					}
					if info.Mode().Perm() != 0600 {
						t.Fatalf("backup mode broadened during rollback: %v", info.Mode())
					}
				}
			}
		}
		return realRename(oldpath, newpath)
	}
	_, err := applyFixture(t, path, data, ops)
	if err == nil || !strings.Contains(err.Error(), "previous bytes restored") {
		t.Fatalf("err=%v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(data) {
		t.Fatal("rollback did not restore original bytes")
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("rollback mode=%v, want 0640", info.Mode())
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "wsb-backup") || strings.Contains(entry.Name(), "wsb-setup-") || strings.Contains(entry.Name(), ".wsb-rollback-") {
			t.Fatalf("residue after rollback: %s", entry.Name())
		}
	}
}

func TestApplyFsyncsBackupAndSyncsDirBeforeRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0640)
	ops := RealOps()
	var events []string
	realFsync := ops.Fsync
	ops.Fsync = func(file *os.File) error {
		if _, err := file.Stat(); err != nil {
			t.Fatalf("fsync on closed file: %v", err)
		}
		name := filepath.Base(file.Name())
		switch {
		case strings.Contains(name, ".wsb-backup-"):
			info, err := file.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0600 {
				t.Fatalf("backup mode at fsync=%v", info.Mode())
			}
			events = append(events, "backup-fsync")
		case strings.Contains(name, ".wsb-setup-"):
			events = append(events, "candidate-fsync")
		}
		return realFsync(file)
	}
	realSyncDir := ops.SyncDir
	ops.SyncDir = func(dir string) error {
		events = append(events, "syncdir")
		return realSyncDir(dir)
	}
	realRename := ops.Rename
	ops.Rename = func(oldpath, newpath string) error {
		events = append(events, "rename")
		return realRename(oldpath, newpath)
	}
	if _, err := applyFixture(t, path, data, ops); err != nil {
		t.Fatal(err)
	}
	index := func(want string) int {
		for i, event := range events {
			if event == want {
				return i
			}
		}
		return -1
	}
	candidate, backup, syncDir, rename := index("candidate-fsync"), index("backup-fsync"), index("syncdir"), index("rename")
	if candidate < 0 || backup < 0 || syncDir < 0 || rename < 0 || !(candidate < backup && backup < syncDir && syncDir < rename) {
		t.Fatalf("wrong fsync/syncdir/rename order: %v", events)
	}
}

func TestApplyBackupFsyncFailureLeavesOriginal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0640)
	ops := RealOps()
	realFsync := ops.Fsync
	ops.Fsync = func(file *os.File) error {
		if strings.Contains(file.Name(), ".wsb-backup-") {
			return errors.New("injected backup fsync failure")
		}
		return realFsync(file)
	}
	if _, err := applyFixture(t, path, data, ops); err == nil || !strings.Contains(err.Error(), "injected backup fsync") {
		t.Fatalf("err=%v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !equalBytes(got, data) {
		t.Fatalf("original changed: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "wsb-backup") || strings.Contains(entry.Name(), ".wsb-setup-") {
			t.Fatalf("residue after backup fsync failure: %s", entry.Name())
		}
	}
}

func recordingPathValidator(t *testing.T, script string) func(string, []byte) error {
	t.Helper()
	native := fakeValidator(t, script)
	return func(path string, data []byte) error {
		if err := ValidateCandidate(data); err != nil {
			return err
		}
		return native.ValidatePath(path)
	}
}

func pathLog(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func TestNativePathValidationSequence(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		data := fixtureConfig(t)
		writeFile(t, path, data, 0640)
		log := filepath.Join(dir, "paths.log")
		ops := RealOps()
		ops.Validate = recordingPathValidator(t, "printf '%s\\n' \"$HERDR_CONFIG_PATH\" >> \""+log+"\"\nexit 0\n")
		if _, err := applyFixture(t, path, data, ops); err != nil {
			t.Fatal(err)
		}
		lines := pathLog(t, log)
		if len(lines) != 2 {
			t.Fatalf("validated paths=%v", lines)
		}
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		if lines[0] == target || filepath.Dir(lines[0]) != filepath.Dir(target) || !strings.HasPrefix(filepath.Base(lines[0]), ".wsb-setup-") {
			t.Fatalf("first path is not the staged candidate: %q", lines[0])
		}
		if lines[1] != target {
			t.Fatalf("second path=%q, want target %q", lines[1], target)
		}
	})
	t.Run("no-op", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		data := []byte(standard)
		writeFile(t, path, data, 0640)
		log := filepath.Join(dir, "paths.log")
		ops := RealOps()
		ops.Validate = recordingPathValidator(t, "printf '%s\\n' \"$HERDR_CONFIG_PATH\" >> \""+log+"\"\nexit 0\n")
		if _, err := applyFixture(t, path, data, ops); err != nil {
			t.Fatal(err)
		}
		lines := pathLog(t, log)
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(lines) != 1 || lines[0] != target {
			t.Fatalf("no-op validated paths=%v, want only %q", lines, target)
		}
	})
	t.Run("create", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "created.toml")
		candidate, _, err := Preview(StandardSkeleton(), ModeSetup)
		if err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(dir, "paths.log")
		ops := RealOps()
		ops.Validate = recordingPathValidator(t, "printf '%s\\n' \"$HERDR_CONFIG_PATH\" >> \""+log+"\"\nexit 0\n")
		if _, err := ApplyCreate(path, candidate, ops); err != nil {
			t.Fatal(err)
		}
		lines := pathLog(t, log)
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(lines) != 2 || filepath.Dir(lines[0]) != filepath.Dir(target) || !strings.HasPrefix(filepath.Base(lines[0]), ".wsb-create-") || lines[1] != target {
			t.Fatalf("create validated paths=%v, want staged file then %q", lines, target)
		}
	})
}

func TestNativePathValidationFailureAndDrift(t *testing.T) {
	t.Run("published native error rolls back", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		data := fixtureConfig(t)
		writeFile(t, path, data, 0640)
		log := filepath.Join(dir, "paths.log")
		script := "printf '%s\\n' \"$HERDR_CONFIG_PATH\" >> \"" + log + "\"\nn=$(wc -l < \"" + log + "\")\nif [ \"$n\" -eq 2 ]; then exit 1; fi\nexit 0\n"
		ops := RealOps()
		ops.Validate = recordingPathValidator(t, script)
		_, err := applyFixture(t, path, data, ops)
		if err == nil || !strings.Contains(err.Error(), "previous bytes restored") {
			t.Fatalf("err=%v", err)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || !equalBytes(got, data) {
			t.Fatalf("original not restored: %v", readErr)
		}
		if lines := pathLog(t, log); len(lines) != 2 {
			t.Fatalf("validated paths=%v", lines)
		}
	})
	t.Run("published drift retains backup", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.toml")
		data := fixtureConfig(t)
		writeFile(t, path, data, 0640)
		log := filepath.Join(dir, "paths.log")
		script := "printf '%s\\n' \"$HERDR_CONFIG_PATH\" >> \"" + log + "\"\nn=$(wc -l < \"" + log + "\")\nif [ \"$n\" -eq 2 ]; then printf '\\n# drift\\n' >> \"$HERDR_CONFIG_PATH\"; fi\nexit 0\n"
		ops := RealOps()
		ops.Validate = recordingPathValidator(t, script)
		if _, err := applyFixture(t, path, data, ops); !errors.Is(err, ErrPostValidateDrift) {
			t.Fatalf("err=%v", err)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || !strings.Contains(string(got), "# drift") {
			t.Fatalf("drift not present: %v", readErr)
		}
		entries, _ := os.ReadDir(dir)
		var backups int
		for _, entry := range entries {
			if strings.Contains(entry.Name(), "wsb-backup") {
				backups++
				info, err := os.Lstat(filepath.Join(dir, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0600 {
					t.Fatalf("backup mode=%v", info.Mode())
				}
			}
		}
		if backups != 1 {
			t.Fatalf("backup count=%d", backups)
		}
	})
	t.Run("create drift keeps foreign target", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "created.toml")
		candidate, _, err := Preview(StandardSkeleton(), ModeSetup)
		if err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(dir, "paths.log")
		script := "printf '%s\\n' \"$HERDR_CONFIG_PATH\" >> \"" + log + "\"\nif [ \"${HERDR_CONFIG_PATH##*/}\" = created.toml ]; then printf '\\n# drift\\n' >> \"$HERDR_CONFIG_PATH\"; fi\nexit 0\n"
		ops := RealOps()
		ops.Validate = recordingPathValidator(t, script)
		if _, err := ApplyCreate(path, candidate, ops); !errors.Is(err, ErrRollbackHeld) {
			t.Fatalf("err=%v", err)
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || !strings.Contains(string(got), "# drift") {
			t.Fatalf("foreign target not preserved: %v", readErr)
		}
	})
}

func TestApplySyncDirFailures(t *testing.T) {
	for _, stage := range []string{"before publish", "after publish"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			data := fixtureConfig(t)
			writeFile(t, path, data, 0640)
			ops := RealOps()
			realSyncDir := ops.SyncDir
			calls := 0
			ops.SyncDir = func(dir string) error {
				calls++
				if stage == "before publish" && calls == 1 || stage == "after publish" && calls == 2 {
					return errors.New("injected syncdir failure")
				}
				return realSyncDir(dir)
			}
			_, err := applyFixture(t, path, data, ops)
			if stage == "before publish" {
				if err == nil || !strings.Contains(err.Error(), "injected syncdir") {
					t.Fatalf("err=%v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "previous bytes restored") {
				t.Fatalf("err=%v", err)
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil || !equalBytes(got, data) {
				t.Fatalf("original not restored: %v", readErr)
			}
			entries, _ := os.ReadDir(dir)
			for _, entry := range entries {
				if strings.Contains(entry.Name(), "wsb-backup") || strings.Contains(entry.Name(), ".wsb-setup-") || strings.Contains(entry.Name(), ".wsb-rollback-") {
					t.Fatalf("residue after %s syncdir failure: %s", stage, entry.Name())
				}
			}
		})
	}
}

func TestApplyPostValidateDriftRetainsBackup(t *testing.T) {
	for _, kind := range []string{"target", "mode", "backup"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			data := fixtureConfig(t)
			writeFile(t, path, data, 0640)
			ops := RealOps()
			calls := 0
			ops.Validate = func(_ string, got []byte) error {
				calls++
				if calls == 1 {
					return ValidateCandidate(got)
				}
				switch kind {
				case "target":
					if err := os.WriteFile(path, append(append([]byte{}, got...), []byte("\n# drift\n")...), 0640); err != nil {
						t.Fatal(err)
					}
				case "mode":
					if err := os.Chmod(path, 0600); err != nil {
						t.Fatal(err)
					}
				case "backup":
					entries, _ := os.ReadDir(dir)
					for _, entry := range entries {
						if strings.Contains(entry.Name(), "wsb-backup") {
							if err := os.WriteFile(filepath.Join(dir, entry.Name()), []byte("corrupt"), 0600); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				return nil
			}
			if _, err := applyFixture(t, path, data, ops); !errors.Is(err, ErrPostValidateDrift) {
				t.Fatalf("err=%v", err)
			}
			entries, _ := os.ReadDir(dir)
			var backups int
			for _, entry := range entries {
				if !strings.Contains(entry.Name(), "wsb-backup") {
					continue
				}
				backups++
				info, err := os.Lstat(filepath.Join(dir, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0600 {
					t.Fatalf("backup mode=%v", info.Mode())
				}
			}
			if backups != 1 {
				t.Fatalf("backup count=%d", backups)
			}
		})
	}
}

func TestRollbackFailuresKeepBackupPrivate(t *testing.T) {
	for _, kind := range []string{"mkdir", "create", "chmod", "fsync", "rename"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			data := fixtureConfig(t)
			writeFile(t, path, data, 0640)
			ops := RealOps()
			ops.Validate = validatorFlip(ValidateCandidate, 2)
			switch kind {
			case "mkdir":
				ops.MkdirTemp = func(string, string) (string, error) {
					return "", errors.New("injected mkdir failure")
				}
			case "create":
				realCreate := ops.CreateTempIn
				ops.CreateTempIn = func(dir, pattern string) (*os.File, error) {
					if pattern == "restore-*" {
						return nil, errors.New("injected create failure")
					}
					return realCreate(dir, pattern)
				}
			case "chmod":
				realChmod := ops.Chmod
				ops.Chmod = func(file *os.File, mode os.FileMode) error {
					if strings.Contains(file.Name(), ".wsb-rollback-") {
						return errors.New("injected chmod failure")
					}
					return realChmod(file, mode)
				}
			case "fsync":
				realFsync := ops.Fsync
				ops.Fsync = func(file *os.File) error {
					if strings.Contains(file.Name(), ".wsb-rollback-") {
						return errors.New("injected fsync failure")
					}
					return realFsync(file)
				}
			case "rename":
				realRename := ops.Rename
				ops.Rename = func(oldpath, newpath string) error {
					if strings.Contains(oldpath, ".wsb-rollback-") {
						return errors.New("injected rename failure")
					}
					return realRename(oldpath, newpath)
				}
			}
			if _, err := applyFixture(t, path, data, ops); !errors.Is(err, ErrRollbackHeld) {
				t.Fatalf("err=%v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(got), "#123123") {
				t.Fatal("target restored despite rollback failure")
			}
			entries, _ := os.ReadDir(dir)
			var backups int
			for _, entry := range entries {
				if strings.Contains(entry.Name(), ".wsb-rollback-") {
					t.Fatalf("rollback artifacts not cleaned: %s", entry.Name())
				}
				if !strings.Contains(entry.Name(), "wsb-backup") {
					continue
				}
				backups++
				info, err := os.Lstat(filepath.Join(dir, entry.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0600 {
					t.Fatalf("backup mode=%v, want 0600", info.Mode())
				}
				saved, err := os.ReadFile(filepath.Join(dir, entry.Name()))
				if err != nil || !equalBytes(saved, data) {
					t.Fatalf("backup bytes changed: %v", err)
				}
			}
			if backups != 1 {
				t.Fatalf("backup count=%d", backups)
			}
		})
	}
}

func TestRollbackRefusesModifiedBackupAndKeepsItPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0640)
	ops := RealOps()
	ops.Validate = validatorFlip(ValidateCandidate, 2)
	realRead := ops.ReadFile
	backupReads := 0
	ops.ReadFile = func(p string) ([]byte, error) {
		got, err := realRead(p)
		if err == nil && strings.Contains(filepath.Base(p), "wsb-backup") {
			backupReads++
			if backupReads == 2 {
				return append(append([]byte{}, got...), 'x'), nil
			}
		}
		return got, err
	}
	if _, err := applyFixture(t, path, data, ops); !errors.Is(err, ErrRollbackHeld) {
		t.Fatalf("err=%v", err)
	}
	entries, _ := os.ReadDir(dir)
	var backups int
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".wsb-rollback-") {
			t.Fatalf("rollback artifacts not cleaned: %s", entry.Name())
		}
		if !strings.Contains(entry.Name(), "wsb-backup") {
			continue
		}
		backups++
		info, err := os.Lstat(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("backup left with broadened mode %v", info.Mode())
		}
	}
	if backups != 1 {
		t.Fatalf("backup count=%d", backups)
	}
}

func TestApplyKeepsBackupWhenRollbackImpossible(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0600)
	ops := RealOps()
	ops.Validate = validatorFlip(ValidateCandidate, 2)
	realRead := ops.ReadFile
	// Corrupt only reads of the published (restyled) content, never the
	// pre-publish original that still carries the wrong fg.
	ops.ReadFile = func(p string) ([]byte, error) {
		dataBytes, err := realRead(p)
		if err == nil && filepath.Base(p) == filepath.Base(path) && !strings.Contains(string(dataBytes), "#123123") {
			return append(append([]byte{}, dataBytes...), 'x'), nil
		}
		return dataBytes, err
	}
	_, err := applyFixture(t, path, data, ops)
	if !errors.Is(err, ErrRollbackHeld) {
		t.Fatalf("err=%v", err)
	}
	entries, _ := os.ReadDir(dir)
	var backups int
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "wsb-backup") {
			backups++
			info, err := os.Lstat(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0600 {
				t.Fatalf("retained backup mode=%v, want 0600", info.Mode())
			}
		}
	}
	if backups != 1 {
		t.Fatalf("backup retention count=%d", backups)
	}
}

func TestApplyCreatePublishesNoReplace(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "created.toml")
	candidate, _, err := Preview(StandardSkeleton(), ModeSetup)
	if err != nil {
		t.Fatal(err)
	}
	result, err := ApplyCreate(path, candidate, RealOps())
	if err != nil {
		t.Fatal(err)
	}
	if result.NoOp {
		t.Fatal("creation reported no-op")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !equalBytes(got, candidate) {
		t.Fatal("published bytes differ from candidate")
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode=%v", info.Mode())
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "wsb-create-") {
			t.Fatalf("temp residue: %s", entry.Name())
		}
	}
	// A second creation must never replace the published file.
	before, _ := os.ReadFile(path)
	_, err = ApplyCreate(path, []byte("# different\n"), RealOps())
	if err == nil {
		t.Fatal("second creation overwrote existing file")
	}
	after, _ := os.ReadFile(path)
	if !equalBytes(before, after) {
		t.Fatal("existing file changed on refused creation")
	}
}

func TestApplyCreateHonorsConfigLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "created.toml")
	lockPath := filepath.Join(dir, "wsb-setup.lock")
	fd, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if err := syscall.Flock(int(fd.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyCreate(path, []byte("candidate"), RealOps()); !errors.Is(err, ErrBusyLock) {
		t.Fatalf("err=%v, want ErrBusyLock", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("creation proceeded under a busy lock")
	}
}

func TestApplyCreateSuddenTargetAppearanceNoReplace(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "created.toml")
	external := []byte("# external\n")
	ops := RealOps()
	realCreate := ops.CreateTempIn
	ops.CreateTempIn = func(dir, pattern string) (*os.File, error) {
		if pattern == ".wsb-create-*" {
			if err := os.WriteFile(path, external, 0600); err != nil {
				t.Fatal(err)
			}
		}
		return realCreate(dir, pattern)
	}
	_, err := ApplyCreate(path, []byte(standard), ops)
	if err == nil || !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "appeared before publish") {
		t.Fatalf("err=%v", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || !equalBytes(got, external) {
		t.Fatalf("external file replaced: %v", readErr)
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".wsb-create-") {
			t.Fatalf("temp residue: %s", entry.Name())
		}
	}
}

func TestApplyCreateRefusesUnsafeDirectory(t *testing.T) {
	base := t.TempDir()
	groupWrite := filepath.Join(base, "group")
	if err := os.Mkdir(groupWrite, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWrite, 0770); err != nil {
		t.Fatal(err)
	}
	_, err := ApplyCreate(filepath.Join(groupWrite, "x.toml"), []byte("data"), RealOps())
	if !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("err=%v", err)
	}
	missing := filepath.Join(base, "absent-dir", "x.toml")
	if _, err := ApplyCreate(missing, []byte("data"), RealOps()); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("missing dir: %v", err)
	}
}

func TestApplyCreateRollsBackOwnFailedValidation(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "created.toml")
	candidate, _, err := Preview(StandardSkeleton(), ModeSetup)
	if err != nil {
		t.Fatal(err)
	}
	ops := RealOps()
	ops.Validate = validatorFlip(ValidateCandidate, 2)
	_, err = ApplyCreate(path, candidate, ops)
	if err == nil || !strings.Contains(err.Error(), "our own file removed") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Fatal("failed creation left a file behind")
	}
}

func TestApplyCreateKeepsForeignModification(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "created.toml")
	candidate, _, err := Preview(StandardSkeleton(), ModeSetup)
	if err != nil {
		t.Fatal(err)
	}
	ops := RealOps()
	// The validator doubles as the external editor: it rewrites the published
	// file before rejecting, so rollback must refuse to destroy foreign bytes.
	ops.Validate = func(p string, b []byte) error {
		if filepath.Base(p) != filepath.Base(path) {
			return ValidateCandidate(b)
		}
		if writeErr := os.WriteFile(path, append(append([]byte{}, b...), "# external edit\n"...), 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
		return errors.New("native rejected")
	}
	_, err = ApplyCreate(path, candidate, ops)
	if !errors.Is(err, ErrRollbackHeld) {
		t.Fatalf("err=%v", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || !strings.Contains(string(got), "# external edit") {
		t.Fatal("foreign modification was destroyed")
	}
}
