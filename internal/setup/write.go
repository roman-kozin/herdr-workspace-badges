package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/doctor"
)

var (
	ErrBusyLock          = errors.New("config lock busy; another writer is active")
	ErrDrift             = errors.New("config changed after preview; run setup again")
	ErrUnsafePath        = errors.New("unsafe config path; manual repair required")
	ErrRollbackHeld      = errors.New("publish validation failed; backup retained for manual recovery")
	ErrPostValidateDrift = errors.New("published config changed after validation; backup retained for manual recovery")
)

// retentionError decorates a fail-closed retention sentinel with the safely
// quoted target and preserved backup paths and a concrete manual step. It never
// embeds configuration content.
func retentionError(target, backup string, err error) error {
	switch {
	case errors.Is(err, ErrRollbackHeld):
		return fmt.Errorf("%w: target %q; previous config preserved at %q; manual recovery: review the target, then copy the preserved backup back to it only if the review confirms it is correct", ErrRollbackHeld, target, backup)
	case errors.Is(err, ErrPostValidateDrift):
		return fmt.Errorf("%w: target %q; preserved backup %q; manual recovery: review the target and the preserved backup, then reconcile them by hand", ErrPostValidateDrift, target, backup)
	}
	return err
}

// Ops are the injectable filesystem boundaries of Apply. Validate receives
// the exact physical path and the bytes expected at that path; production
// wires the structural guard and native path validator separately.
type Ops struct {
	Lstat        func(string) (os.FileInfo, error)
	ReadFile     func(string) ([]byte, error)
	CreateTempIn func(dir, pattern string) (*os.File, error)
	MkdirTemp    func(dir, pattern string) (string, error)
	Remove       func(string) error
	Chmod        func(string, os.FileMode) error
	Rename       func(oldpath, newpath string) error
	Fsync        func(*os.File) error
	SyncDir      func(string) error
	Validate     func(path string, data []byte) error
}

// RealOps wires filesystem boundaries and the structural guard only. The
// production CLI replaces Validate with the native path-aware validator.
func RealOps() Ops {
	return Ops{
		Lstat:        os.Lstat,
		ReadFile:     os.ReadFile,
		CreateTempIn: os.CreateTemp,
		MkdirTemp:    os.MkdirTemp,
		Remove:       os.Remove,
		Chmod:        os.Chmod,
		Rename:       os.Rename,
		Fsync:        func(f *os.File) error { return f.Sync() },
		SyncDir:      syncDir,
		Validate:     func(_ string, data []byte) error { return ValidateCandidate(data) },
	}
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// ValidateCandidate rejects structurally broken sidebar TOML. Native
// `herdr config check` invocation over HERDR_CONFIG_PATH remains a separate
// integration decision; this guard never accepts unparseable input.
func ValidateCandidate(data []byte) error {
	for _, finding := range doctor.CheckTOML(data) {
		switch finding.Cause {
		case "invalid_toml", "invalid_shape":
			return ErrInvalidTOML
		case "row_limit", "token_limit", "rule_limit", "non_text_rules":
			return ErrOverLimit
		}
	}
	return nil
}

// Result reports whether Apply performed any write.
type Result struct{ NoOp bool }

// ConfigPath resolves the documented precedence without touching defaults:
// HERDR_CONFIG_PATH, then XDG_CONFIG_HOME/herdr/config.toml, then
// HOME/.config/herdr/config.toml. Release binaries only; the debug -dev name
// is deliberately not consulted here.
func ConfigPath(lookup func(string) (string, bool)) (string, error) {
	if path, ok := lookup("HERDR_CONFIG_PATH"); ok && path != "" {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return "", ErrUnsafePath
		}
		return path, nil
	}
	if dir, ok := lookup("XDG_CONFIG_HOME"); ok && dir != "" {
		return filepath.Join(dir, "herdr", "config.toml"), nil
	}
	if home, ok := lookup("HOME"); ok && home != "" {
		return filepath.Join(home, ".config", "herdr", "config.toml"), nil
	}
	return "", ErrUnsafePath
}

// Apply executes the approved safe-write sequence against the previewed
// original bytes: lock among our own writers, identity+bytes recheck, private
// candidate in the same directory, exclusive 0600 backup, atomic publish with
// fsync, post-publish validation and byte-exact rollback only while our own
// bytes and inode still hold. Any refusal leaves zero changes.
func Apply(path string, previewInfo os.FileInfo, original []byte, ops Ops, mode Mode) (Result, error) {
	candidate, _, err := Preview(original, mode)
	if err != nil {
		return Result{}, err
	}
	info, err := ops.Lstat(path)
	if err != nil {
		return Result{}, ErrDrift
	}
	if err := guardFile(info); err != nil {
		return Result{}, err
	}
	unchanged := func(info os.FileInfo) bool {
		return guardFile(info) == nil && os.SameFile(previewInfo, info) && previewInfo.Mode() == info.Mode()
	}
	if !unchanged(info) {
		return Result{}, ErrDrift
	}
	matchesPreview := func() bool {
		current, readErr := ops.ReadFile(path)
		info, statErr := ops.Lstat(path)
		return readErr == nil && statErr == nil && unchanged(info) && bytes.Equal(current, original)
	}
	if bytes.Equal(candidate, original) {
		if !matchesPreview() {
			return Result{}, ErrDrift
		}
		// No-op still validates the configured bytes at the real target path;
		// callers may Refresh.
		if err := validatePath(path, info, original, ops); err != nil {
			return Result{}, err
		}
		if !matchesPreview() {
			return Result{}, ErrDrift
		}
		return Result{NoOp: true}, nil
	}
	unlock, err := lockConfig(filepath.Dir(path))
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	if !matchesPreview() {
		return Result{}, ErrDrift
	}
	temp, err := ops.CreateTempIn(filepath.Dir(path), ".wsb-setup-*")
	if err != nil {
		return Result{}, err
	}
	tempPath := temp.Name()
	cleanup := func() { os.Remove(tempPath) }
	if _, err := temp.Write(candidate); err != nil {
		temp.Close()
		cleanup()
		return Result{}, err
	}
	if err := ops.Chmod(tempPath, info.Mode().Perm()); err != nil {
		temp.Close()
		cleanup()
		return Result{}, err
	}
	if err := ops.Fsync(temp); err != nil {
		temp.Close()
		cleanup()
		return Result{}, err
	}
	temp.Close()
	tempInfo, err := ops.Lstat(tempPath)
	if err != nil {
		cleanup()
		return Result{}, err
	}
	if err := validatePath(tempPath, tempInfo, candidate, ops); err != nil {
		cleanup()
		return Result{}, err
	}
	backup, err := writeBackup(path, original, ops)
	if err != nil {
		cleanup()
		return Result{}, err
	}
	backupInfo, err := ops.Lstat(backup)
	if err != nil || guardFile(backupInfo) != nil || backupInfo.Mode().Perm() != 0600 {
		_ = removeIfSame(backup, backupInfo, ops)
		cleanup()
		return Result{}, ErrUnsafePath
	}
	if err := ops.SyncDir(filepath.Dir(path)); err != nil {
		_ = removeIfSame(backup, backupInfo, ops)
		cleanup()
		return Result{}, err
	}
	if !matchesPreview() || !matchesBackup(backup, backupInfo, original, ops) {
		_ = removeIfSame(backup, backupInfo, ops)
		cleanup()
		return Result{}, ErrDrift
	}
	if err := ops.Rename(tempPath, path); err != nil {
		_ = removeIfSame(backup, backupInfo, ops)
		cleanup()
		return Result{}, err
	}
	if err := ops.SyncDir(filepath.Dir(path)); err != nil {
		res, rerr := rollback(path, backup, backupInfo, previewInfo.Mode().Perm(), original, tempInfo, candidate, ops)
		return res, retentionError(path, backup, rerr)
	}
	published, statErr := ops.Lstat(path)
	got, readErr := ops.ReadFile(path)
	if statErr != nil || readErr != nil || !os.SameFile(tempInfo, published) || !equalBytes(got, candidate) {
		return Result{}, retentionError(path, backup, ErrRollbackHeld)
	}
	if err := validatePath(path, tempInfo, candidate, ops); err != nil {
		if errors.Is(err, ErrDrift) {
			return Result{}, retentionError(path, backup, ErrPostValidateDrift)
		}
		res, rerr := rollback(path, backup, backupInfo, previewInfo.Mode().Perm(), original, tempInfo, candidate, ops)
		return res, retentionError(path, backup, rerr)
	}
	published, statErr = ops.Lstat(path)
	publishedBytes, readErr := ops.ReadFile(path)
	if statErr != nil || readErr != nil || !os.SameFile(tempInfo, published) || guardFile(published) != nil ||
		published.Mode().Perm() != info.Mode().Perm() || !equalBytes(publishedBytes, candidate) ||
		!matchesBackup(backup, backupInfo, original, ops) {
		return Result{}, retentionError(path, backup, ErrPostValidateDrift)
	}
	if !removeIfSame(backup, backupInfo, ops) {
		return Result{}, retentionError(path, backup, ErrRollbackHeld)
	}
	return Result{}, nil
}

func matchesFile(path string, info os.FileInfo, want []byte, ops Ops) bool {
	current, err := ops.Lstat(path)
	if err != nil || !os.SameFile(info, current) || guardFile(current) != nil {
		return false
	}
	got, err := ops.ReadFile(path)
	return err == nil && equalBytes(got, want)
}

func matchesBackup(path string, info os.FileInfo, original []byte, ops Ops) bool {
	current, err := ops.Lstat(path)
	return err == nil && os.SameFile(info, current) && guardFile(current) == nil &&
		current.Mode().Perm() == 0600 && matchesFile(path, info, original, ops)
}

func matchesRestore(path string, info os.FileInfo, mode os.FileMode, original []byte, ops Ops) bool {
	current, err := ops.Lstat(path)
	if err != nil || !os.SameFile(info, current) || guardFile(current) != nil || current.Mode().Perm() != mode {
		return false
	}
	got, err := ops.ReadFile(path)
	return err == nil && equalBytes(got, original)
}

func validatePath(path string, info os.FileInfo, want []byte, ops Ops) error {
	if !matchesFile(path, info, want, ops) {
		return ErrDrift
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(physical) {
		return ErrUnsafePath
	}
	physicalInfo, err := ops.Lstat(physical)
	if err != nil || !os.SameFile(info, physicalInfo) {
		return ErrUnsafePath
	}
	if err := ops.Validate(physical, want); err != nil {
		return err
	}
	if !matchesFile(path, info, want, ops) {
		return ErrDrift
	}
	physicalInfo, err = ops.Lstat(physical)
	if err != nil || !os.SameFile(info, physicalInfo) {
		return ErrDrift
	}
	return nil
}

func privateDir(info os.FileInfo) bool {
	if info == nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0700 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func removeIfSame(path string, info os.FileInfo, ops Ops) bool {
	if info == nil {
		return false
	}
	current, err := ops.Lstat(path)
	if err != nil || !os.SameFile(info, current) {
		return false
	}
	return ops.Remove(path) == nil
}

// rollback never changes the 0600 backup. It prepares a separate restore file
// with the original mode inside a private 0700 directory on the same
// filesystem, fsyncs it, rechecks both backup and published target, then
// atomically replaces the target. Any failure keeps the backup private.
func rollback(path, backup string, backupInfo os.FileInfo, mode os.FileMode, original []byte, published os.FileInfo, candidate []byte, ops Ops) (Result, error) {
	if !matchesFile(path, published, candidate, ops) || !matchesBackup(backup, backupInfo, original, ops) {
		return Result{}, ErrRollbackHeld
	}
	dir := filepath.Dir(path)
	restoreDir, err := ops.MkdirTemp(dir, ".wsb-rollback-*")
	if err != nil {
		return Result{}, ErrRollbackHeld
	}
	dirInfo, err := ops.Lstat(restoreDir)
	if err != nil || !privateDir(dirInfo) {
		if err == nil {
			removeIfSame(restoreDir, dirInfo, ops)
		} else {
			_ = ops.Remove(restoreDir)
		}
		return Result{}, ErrRollbackHeld
	}
	restorePath := ""
	var restoreInfo os.FileInfo
	cleanup := func() {
		if restorePath != "" {
			removeIfSame(restorePath, restoreInfo, ops)
		}
		removeIfSame(restoreDir, dirInfo, ops)
	}
	file, err := ops.CreateTempIn(restoreDir, "restore-*")
	if err != nil {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	restorePath = file.Name()
	restoreInfo, err = file.Stat()
	if err != nil {
		file.Close()
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if _, err := file.Write(original); err != nil {
		file.Close()
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if err := ops.Chmod(restorePath, mode); err != nil {
		file.Close()
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if err := ops.Fsync(file); err != nil {
		file.Close()
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if err := file.Close(); err != nil {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	currentInfo, err := ops.Lstat(restorePath)
	if err != nil || !os.SameFile(restoreInfo, currentInfo) || guardFile(currentInfo) != nil || currentInfo.Mode().Perm() != mode {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	restoreInfo = currentInfo
	restored, err := ops.ReadFile(restorePath)
	if err != nil || !equalBytes(restored, original) {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if err := ops.SyncDir(restoreDir); err != nil {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if !matchesFile(path, published, candidate, ops) || !matchesBackup(backup, backupInfo, original, ops) ||
		!matchesRestore(restorePath, restoreInfo, mode, original, ops) {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if err := ops.Rename(restorePath, path); err != nil {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	restorePath = ""
	if err := ops.SyncDir(dir); err != nil {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	targetInfo, statErr := ops.Lstat(path)
	targetBytes, readErr := ops.ReadFile(path)
	if statErr != nil || readErr != nil || !os.SameFile(restoreInfo, targetInfo) ||
		targetInfo.Mode().Perm() != mode || !equalBytes(targetBytes, original) {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	if !matchesBackup(backup, backupInfo, original, ops) || !removeIfSame(backup, backupInfo, ops) {
		cleanup()
		return Result{}, ErrRollbackHeld
	}
	cleanup()
	return Result{}, errors.New("published config failed validation; previous bytes restored")
}

func equalBytes(a, b []byte) bool { return string(a) == string(b) }

// StandardSkeleton is the proven unmarked default layout from the pinned
// Herdr v0.9.5 sources used when Setup creates a missing file after YES.
func StandardSkeleton() []byte {
	return []byte("# Standard Herdr sidebar defaults (herdrdev/herdr@2ecf19a9 src/main.rs:355,366; src/config/sidebar.rs Default impls).\n" +
		"[ui.sidebar.spaces]\nrows = [[\"state_icon\", \"workspace\"], [\"branch\", \"git_status\"]]\n\n" +
		"[ui.sidebar.agents]\nrows = [[\"state_icon\", \"machine\", \"workspace\", \"tab\"], [\"agent\"]]\n")
}

// ApplyCreate publishes a brand-new config without ever replacing an existing
// path: the candidate is written fsynced into the same directory and linked
// atomically with O_EXCL semantics (link fails when the target appeared).
// Rollback removes only our own inode+bytes after confirmed identity; an
// externally modified result is kept for manual recovery.
func ApplyCreate(path string, candidate []byte, ops Ops) (Result, error) {
	dir := filepath.Dir(path)
	info, err := ops.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Result{}, ErrUnsafePath
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (stat.Uid != uint32(os.Geteuid()) && stat.Uid != 0) ||
		(info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0) {
		return Result{}, ErrUnsafePath
	}
	unlock, err := lockConfig(dir)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	temp, err := ops.CreateTempIn(dir, ".wsb-create-*")
	if err != nil {
		return Result{}, err
	}
	tempPath := temp.Name()
	fail := func(err error) (Result, error) {
		os.Remove(tempPath)
		return Result{}, err
	}
	if _, err := temp.Write(candidate); err != nil {
		temp.Close()
		return fail(err)
	}
	if err := ops.Chmod(tempPath, 0600); err != nil {
		temp.Close()
		return fail(err)
	}
	if err := ops.Fsync(temp); err != nil {
		temp.Close()
		return fail(err)
	}
	temp.Close()
	published, err := ops.Lstat(tempPath)
	if err != nil {
		return fail(err)
	}
	if err := os.Link(tempPath, path); err != nil {
		// The target exists or appeared: never overwrite, refuse manually.
		return fail(errors.New("config file appeared before publish; no replacement performed; run again after manual review"))
	}
	os.Remove(tempPath)
	syncErr := ops.SyncDir(dir)
	got, readErr := ops.ReadFile(path)
	current, statErr := ops.Lstat(path)
	own := statErr == nil && readErr == nil && os.SameFile(published, current) && guardFile(current) == nil && equalBytes(got, candidate)
	if !own {
		// The published path is gone or externally changed: never overwrite it.
		// This is the create path, so there is no backup to point at.
		if syncErr != nil {
			return Result{}, fmt.Errorf("config published to %q but directory sync failed and the published file is not confirmed as ours; manual review required: %w", path, syncErr)
		}
		return Result{}, fmt.Errorf("config published to %q but the published file is not confirmed as ours; manual review required before retrying setup", path)
	}
	// The file is preserved and ours: do not skip safe validation even when the
	// directory sync failed.
	if err := validatePath(path, published, candidate, ops); err != nil {
		// Roll back only while the published file is still exactly ours.
		final, finalStatErr := ops.Lstat(path)
		finalBytes, finalReadErr := ops.ReadFile(path)
		if finalStatErr != nil || finalReadErr != nil || !os.SameFile(published, final) || !equalBytes(finalBytes, candidate) {
			return Result{}, ErrRollbackHeld
		}
		if rmErr := os.Remove(path); rmErr != nil {
			return Result{}, ErrRollbackHeld
		}
		_ = ops.SyncDir(dir)
		return Result{}, errors.New("created config failed validation; our own file removed")
	}
	if syncErr != nil {
		return Result{}, fmt.Errorf("config created and validated at %q but directory sync failed; durability unconfirmed; run setup again to verify: %w", path, syncErr)
	}
	return Result{}, nil
}

func guardFile(info os.FileInfo) error {
	if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ErrUnsafePath
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) {
		return ErrUnsafePath
	}
	if stat.Nlink != 1 {
		return ErrUnsafePath
	}
	return nil
}

func nonce() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func writeBackup(path string, original []byte, ops Ops) (string, error) {
	backup := path + ".wsb-backup-" + nonce()
	fd, err := os.OpenFile(backup, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return "", err
	}
	info, err := fd.Stat()
	if err != nil {
		_ = fd.Close()
		return "", err
	}
	cleanup := func() { _ = removeIfSame(backup, info, ops) }
	if _, err := fd.Write(original); err != nil {
		_ = fd.Close()
		cleanup()
		return "", err
	}
	if err := ops.Fsync(fd); err != nil {
		_ = fd.Close()
		cleanup()
		return "", err
	}
	if err := fd.Close(); err != nil {
		cleanup()
		return "", err
	}
	return backup, nil
}

func validConfigLock(info os.FileInfo) bool {
	return guardFile(info) == nil && info.Mode() == 0600 && info.Size() == 0
}

func validConfigLockPath(file *os.File, dir string, originalDir os.FileInfo) bool {
	a, statErr := file.Stat()
	b, pathErr := os.Lstat(file.Name())
	d, dirErr := os.Lstat(dir)
	return statErr == nil && pathErr == nil && dirErr == nil && os.SameFile(originalDir, d) &&
		d.Mode() == originalDir.Mode() && ownedConfigDir(d) && os.SameFile(a, b) && validConfigLock(a) && validConfigLock(b)
}

func ownedConfigDir(info os.FileInfo) bool {
	owner, ok := info.Sys().(*syscall.Stat_t)
	return ok && owner.Uid == uint32(os.Geteuid()) && info.IsDir() && info.Mode().Perm()&022 == 0
}

// lockConfig coordinates our own writers with an empty 0600 flock file in the
// config directory, mirroring the session-lock discipline. It never repairs
// or deletes existing files.
func lockConfig(dir string) (func(), error) {
	refused := errors.New("unsafe or busy config lock")
	info, err := os.Lstat(dir)
	if err != nil || !ownedConfigDir(info) {
		return nil, refused
	}
	path := filepath.Join(dir, "wsb-setup.lock")
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, refused
	}
	file := os.NewFile(uintptr(fd), path)
	release := func() { _ = file.Close() }
	valid := func() bool { return validConfigLockPath(file, dir, info) }
	wait, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !valid() {
			release()
			return nil, refused
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if !valid() {
				release()
				return nil, refused
			}
			return release, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			release()
			return nil, refused
		}
		select {
		case <-wait.Done():
			release()
			return nil, ErrBusyLock
		case <-ticker.C:
		}
	}
}
