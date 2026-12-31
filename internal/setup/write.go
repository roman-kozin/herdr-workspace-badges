package setup

import (
	"bytes"
	"context"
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
	ErrRollbackHeld      = errors.New("could not confirm a safe publish or rollback")
	ErrPostValidateDrift = errors.New("published config or backup changed during or after validation")
)

// Ops are the filesystem boundaries of the transaction. Validate receives a
// physical path and the bytes expected at that path.
type Ops struct {
	Lstat         func(string) (os.FileInfo, error)
	ReadFile      func(string) ([]byte, error)
	CreateTempIn  func(dir, pattern string) (*os.File, error)
	MkdirTemp     func(dir, pattern string) (string, error)
	Remove        func(string) error
	Chmod         func(*os.File, os.FileMode) error
	Rename        func(oldpath, newpath string) error
	Link          func(oldpath, newpath string) error
	Fsync         func(*os.File) error
	SyncDir       func(string) error
	Validate      func(path string, data []byte) error
	BeforePublish func() error
}

func RealOps() Ops {
	return Ops{
		Lstat: os.Lstat, ReadFile: readConfig, CreateTempIn: os.CreateTemp, MkdirTemp: os.MkdirTemp,
		Remove: os.Remove, Chmod: (*os.File).Chmod, Rename: os.Rename, Link: os.Link,
		Fsync: (*os.File).Sync, SyncDir: syncDir,
		Validate: func(_ string, data []byte) error { return ValidateCandidate(data) },
	}
}

func syncDir(dir string) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func ValidateCandidate(data []byte) error {
	if len(data) > configLimit {
		return ErrConfigSize
	}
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

// Result reports whether the successful config step left the TOML unchanged.
type Result struct{ NoOp bool }

type transaction struct {
	*Target
	ops        Ops
	lockValid  func() bool
	lost       error
	restoreDir directory
	backupPath string
	uncertain  bool // publication/rollback may have changed the target
}

func (tx *transaction) check() error {
	if tx.lost != nil {
		return tx.lost
	}
	tx.lost = tx.Target.check()
	if tx.lost == nil && !tx.lockValid() {
		tx.lost = fmt.Errorf("%w: lock %q changed", ErrGuardLost, filepath.Join(tx.dirs[0].path, "wsb-setup.lock"))
	}
	if tx.lost == nil && tx.restoreDir.path != "" {
		d := tx.restoreDir
		info, err := os.Lstat(d.path)
		if err != nil || !os.SameFile(d.info, info) || !ownedConfigDir(info) || info.Mode() != d.info.Mode() {
			tx.lost = fmt.Errorf("%w: restore directory %q changed", ErrGuardLost, d.path)
		}
	}
	return tx.lost
}

// shortcut: checks bracket syscalls, not atomic CAS against non-cooperating
// same-UID writers; a stronger contract requires a different write protocol.
func (tx *transaction) step(op func() error) error {
	if err := tx.check(); err != nil {
		return err
	}
	return combine(QuotedCause(op()), tx.check())
}

func combine(first, second error) error {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return fmt.Errorf("%w; %w", first, second)
}

func (tx *transaction) finish(err *error) {
	if check := tx.check(); !errors.Is(*err, ErrGuardLost) {
		*err = combine(*err, check)
	}
	if tx.uncertain || tx.lost != nil {
		if tx.backupPath == "" {
			*err = fmt.Errorf("target %q: %w; manual recovery: inspect the target and any staged artifacts before retrying; no backup was created", tx.path, *err)
		} else {
			*err = fmt.Errorf("target %q: %w; manual recovery: inspect the target and possible backup at %q; the backup may be missing or changed; verify identity, permissions and contents before restoring anything", tx.path, *err, tx.backupPath)
		}
	}
}

func (t *Target) begin(ops Ops) (*transaction, func(), error) {
	if err := t.check(); err != nil {
		return nil, nil, err
	}
	release, valid, err := lockConfig(t.dirs[0].path, t.dirs[0].info, t.check)
	if err != nil {
		return nil, nil, err
	}
	return &transaction{Target: t, ops: ops, lockValid: valid}, release, nil
}

type artifact struct {
	path string
	info os.FileInfo
}

func (tx *transaction) matches(a artifact, want []byte) error {
	if err := tx.check(); err != nil {
		return err
	}
	got, info, err := readSnapshot(a.path, tx.ops)
	if err != nil {
		return combine(ErrDrift, err)
	}
	if a.info == nil || !os.SameFile(a.info, info) || info.Mode() != a.info.Mode() || !bytes.Equal(got, want) {
		return ErrDrift
	}
	return tx.check()
}

func (tx *transaction) validate(a artifact, want []byte) (validation, drift error) {
	if err := tx.matches(a, want); err != nil {
		return nil, err
	}
	validation = QuotedCause(tx.ops.Validate(a.path, want))
	if err := tx.check(); err != nil {
		return validation, err
	}
	return validation, tx.matches(a, want)
}

func (tx *transaction) stage(a *artifact, dir, pattern string, data []byte, mode os.FileMode) error {
	var f *os.File
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	if err := tx.step(func() error {
		var err error
		f, err = tx.ops.CreateTempIn(dir, pattern)
		if err != nil {
			return err
		}
		a.path = f.Name()
		a.info, err = f.Stat()
		return err
	}); err != nil {
		return err
	}
	for _, op := range []func() error{
		func() error { _, err := f.Write(data); return err },
		func() error { return tx.ops.Chmod(f, mode) },
		func() error { return tx.ops.Fsync(f) },
	} {
		if err := tx.step(func() error {
			if err := tx.inspect(*a, 1); err != nil {
				return err
			}
			if err := tx.check(); err != nil {
				return err
			}
			err := op()
			info, statErr := f.Stat()
			if statErr == nil {
				a.info = info
			}
			return combine(err, statErr)
		}); err != nil {
			return err
		}
		if err := tx.inspect(*a, 1); err != nil {
			return err
		}
	}
	if a.info.Mode() != mode {
		return ErrDrift
	}
	err := f.Close()
	f = nil
	return QuotedCause(err)
}

func (tx *transaction) inspect(a artifact, links uint64) error {
	info, err := tx.ops.Lstat(a.path)
	if err != nil {
		return QuotedCause(err)
	}
	if a.info == nil || !sameSnapshot(a.info, info) || !info.Mode().IsRegular() || !ownerOK(info, false) || linkCount(info) != links {
		return ErrDrift
	}
	return nil
}

func (tx *transaction) remove(a artifact, links uint64) error {
	return tx.step(func() error {
		if err := tx.inspect(a, links); err != nil {
			return err
		}
		if err := tx.check(); err != nil {
			return err
		}
		if err := tx.ops.Remove(a.path); err != nil {
			return err
		}
		if err := tx.absent(a.path); err != nil {
			return err
		}
		return nil
	})
}

func (tx *transaction) absent(path string) error {
	_, err := tx.ops.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return combine(ErrDrift, QuotedCause(err))
}

func (tx *transaction) cleanDraft(a *artifact, err *error) {
	if a.path == "" || tx.lost != nil || tx.uncertain && errors.Is(*err, ErrDrift) {
		return
	}
	if cleanup := tx.remove(*a, 1); cleanup != nil {
		*err = combine(*err, fmt.Errorf("staged file %q cleanup unconfirmed; review it manually: %w", a.path, cleanup))
	}
}

// Apply applies the preview under a persistent advisory lock, including no-op.
func (t *Target) Apply(previewInfo os.FileInfo, original []byte, ops Ops, mode Mode) (_ Result, err error) {
	candidate, _, err := Preview(original, mode)
	if err != nil {
		return Result{}, err
	}
	return t.applyCandidate(previewInfo, original, candidate, ops)
}

func (t *Target) applyCandidate(previewInfo os.FileInfo, original, candidate []byte, ops Ops) (_ Result, err error) {
	if len(candidate) > configLimit {
		return Result{}, ErrConfigSize
	}
	if err := guardFile(previewInfo); err != nil {
		return Result{}, err
	}
	tx, release, err := t.begin(ops)
	if err != nil {
		return Result{}, err
	}
	defer release()
	defer tx.finish(&err)
	dir := t.dirs[0].path
	previous := artifact{t.path, previewInfo}
	if err := tx.matches(previous, original); err != nil {
		return Result{}, err
	}
	if bytes.Equal(candidate, original) {
		validation, drift := tx.validate(previous, original)
		return Result{NoOp: true}, combine(validation, drift)
	}
	var temp, backup artifact
	defer tx.cleanDraft(&temp, &err)
	if err := tx.stage(&temp, dir, ".wsb-setup-*", candidate, previewInfo.Mode().Perm()); err != nil {
		return Result{}, err
	}
	if validation, drift := tx.validate(temp, candidate); validation != nil || drift != nil {
		return Result{}, combine(validation, drift)
	}
	// Verify the original before creating a private copy and again immediately
	// before replacing it. The backup remains 0600 throughout rollback.
	if err := tx.matches(previous, original); err != nil {
		return Result{}, err
	}
	keepBackup := false
	defer func() {
		if backup.path == "" || keepBackup || tx.lost != nil {
			return
		}
		if check := combine(tx.matches(previous, original), tx.matches(backup, original)); check != nil {
			tx.uncertain = true
			err = combine(err, check)
			return
		}
		if cleanup := tx.remove(backup, 1); cleanup != nil {
			tx.uncertain = true
			err = combine(err, cleanup)
		}
	}()
	err = tx.stage(&backup, dir, filepath.Base(t.path)+".wsb-backup-*", original, 0600)
	tx.backupPath = backup.path
	if err != nil {
		return Result{}, err
	}
	if err := tx.step(func() error { return ops.SyncDir(dir) }); err != nil {
		return Result{}, err
	}
	if ops.BeforePublish != nil {
		if err := ops.BeforePublish(); err != nil {
			return Result{}, err
		}
	}
	if err := combine(tx.matches(temp, candidate), combine(tx.matches(backup, original), tx.matches(previous, original))); err != nil {
		keepBackup, tx.uncertain = true, true
		return Result{}, err
	}
	if err := tx.step(func() error {
		keepBackup, tx.uncertain = true, true
		return ops.Rename(temp.path, t.path)
	}); err != nil {
		return Result{}, err
	}
	published := artifact{t.path, temp.info}
	temp.path = ""
	if err := tx.step(func() error { return ops.SyncDir(dir) }); err != nil {
		return Result{}, tx.rollback(published, backup, candidate, original, err)
	}
	if err := tx.matches(published, candidate); err != nil {
		return Result{}, combine(ErrRollbackHeld, err)
	}
	validation, drift := tx.validate(published, candidate)
	if drift != nil {
		return Result{}, combine(ErrPostValidateDrift, combine(drift, validation))
	}
	if validation != nil {
		return Result{}, tx.rollback(published, backup, candidate, original, validation)
	}
	if err := tx.finalize(published, backup, candidate, original); err != nil {
		return Result{}, err
	}
	tx.uncertain = false
	return Result{}, nil
}

func (tx *transaction) finalize(target, backup artifact, data, original []byte) error {
	if err := combine(tx.matches(target, data), tx.matches(backup, original)); err != nil {
		return combine(ErrPostValidateDrift, err)
	}
	if err := tx.remove(backup, 1); err != nil {
		return fmt.Errorf("%w: backup cleanup unconfirmed: %w", ErrRollbackHeld, err)
	}
	if err := tx.matches(target, data); err != nil {
		return combine(ErrPostValidateDrift, err)
	}
	return nil
}

func (tx *transaction) rollback(published, backup artifact, candidate, original []byte, cause error) (err error) {
	defer func() {
		if tx.uncertain {
			err = combine(ErrRollbackHeld, combine(cause, err))
		}
	}()
	if err := combine(tx.matches(published, candidate), tx.matches(backup, original)); err != nil {
		return err
	}
	dir := tx.dirs[0].path
	if err := tx.step(func() error {
		path, err := tx.ops.MkdirTemp(dir, ".wsb-rollback-*")
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !ownedConfigDir(info) || info.Mode() != os.ModeDir|0700 {
			return ErrUnsafePath
		}
		tx.restoreDir = directory{path, info}
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		if tx.lost == nil && !errors.Is(err, ErrDrift) && tx.restoreDir.path != "" {
			err = combine(err, tx.removeRestoreDir())
		}
	}()
	var restore artifact
	defer tx.cleanDraft(&restore, &err)
	if err := tx.stage(&restore, tx.restoreDir.path, "restore-*", original, published.info.Mode().Perm()); err != nil {
		return err
	}
	if err := tx.step(func() error { return tx.ops.SyncDir(tx.restoreDir.path) }); err != nil {
		return err
	}
	if err := combine(tx.matches(restore, original), combine(tx.matches(backup, original), tx.matches(published, candidate))); err != nil {
		return err
	}
	if err := tx.step(func() error { return tx.ops.Rename(restore.path, tx.path) }); err != nil {
		return err
	}
	target := artifact{tx.path, restore.info}
	restore.path = ""
	if err := tx.removeRestoreDir(); err != nil {
		return err
	}
	if err := tx.step(func() error { return tx.ops.SyncDir(dir) }); err != nil {
		return err
	}
	if err := tx.finalize(target, backup, original, original); err != nil {
		return err
	}
	tx.uncertain = false
	return fmt.Errorf("publish failed; previous bytes restored: %w", cause)
}

func (tx *transaction) removeRestoreDir() error {
	return tx.step(func() error {
		path := tx.restoreDir.path
		if err := tx.ops.Remove(path); err != nil {
			return err
		}
		tx.restoreDir = directory{}
		return tx.absent(path)
	})
}

// StandardSkeleton is the proven unmarked default layout from the pinned
// Herdr v0.9.5 sources used when Setup creates a missing file after YES.
func StandardSkeleton() []byte {
	return []byte("# Standard Herdr sidebar defaults (herdrdev/herdr@2ecf19a9 src/main.rs:355,366; src/config/sidebar.rs Default impls).\n" +
		"[ui.sidebar.spaces]\nrows = [[\"state_icon\", \"workspace\"], [\"branch\", \"git_status\"]]\n\n" +
		"[ui.sidebar.agents]\nrows = [[\"state_icon\", \"machine\", \"workspace\", \"tab\"], [\"agent\"]]\n")
}

// ApplyCreate validates a staged candidate before Link and the exact physical
// target afterward. Link never replaces a suddenly appearing target.
func (t *Target) ApplyCreate(candidate []byte, ops Ops) (_ Result, err error) {
	if len(candidate) > configLimit {
		return Result{}, ErrConfigSize
	}
	tx, release, err := t.begin(ops)
	if err != nil {
		return Result{}, err
	}
	defer release()
	defer tx.finish(&err)
	dir := t.dirs[0].path
	var temp artifact
	linked := false
	defer func() {
		if !linked {
			tx.cleanDraft(&temp, &err)
		}
	}()
	if err := tx.stage(&temp, dir, ".wsb-create-*", candidate, 0600); err != nil {
		return Result{}, err
	}
	if validation, drift := tx.validate(temp, candidate); validation != nil || drift != nil {
		return Result{}, combine(validation, drift)
	}
	if ops.BeforePublish != nil {
		if err := ops.BeforePublish(); err != nil {
			return Result{}, err
		}
		if err := tx.matches(temp, candidate); err != nil {
			return Result{}, err
		}
	}
	if err := tx.step(func() error {
		err := ops.Link(temp.path, t.path)
		linked, tx.uncertain = err == nil, err == nil
		return err
	}); err != nil {
		if errors.Is(err, os.ErrExist) {
			err = fmt.Errorf("config file %q appeared before publish; no replacement performed; review before retrying: %w", t.path, err)
		}
		return Result{}, err
	}
	published := artifact{t.path, temp.info}
	if err := tx.inspect(published, 2); err != nil {
		return Result{}, combine(ErrRollbackHeld, err)
	}
	if err := tx.remove(temp, 2); err != nil {
		return Result{}, combine(ErrRollbackHeld, err)
	}
	syncErr := tx.step(func() error { return ops.SyncDir(dir) })
	validation, drift := tx.validate(published, candidate)
	if drift != nil {
		return Result{}, fmt.Errorf("%w: published file not confirmed as ours: %w", ErrRollbackHeld, combine(drift, combine(syncErr, validation)))
	}
	if validation != nil {
		if err := tx.remove(published, 1); err != nil {
			return Result{}, combine(ErrRollbackHeld, combine(validation, combine(syncErr, err)))
		}
		if err := tx.step(func() error { return ops.SyncDir(dir) }); err != nil {
			return Result{}, fmt.Errorf("created config failed validation; our own file removed but directory sync failed: %w", combine(validation, combine(syncErr, err)))
		}
		tx.uncertain = false
		return Result{}, fmt.Errorf("created config failed validation; our own file removed: %w", combine(validation, syncErr))
	}
	if syncErr != nil {
		return Result{}, fmt.Errorf("config created and validated at %q but directory sync failed; durability unconfirmed: %w", t.path, syncErr)
	}
	tx.uncertain = false
	return Result{}, nil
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

// lockConfig never removes or repairs the persistent lock. Both the FD and
// its binding are checked for as long as a caller holds the lock.
func lockConfig(dir string, info os.FileInfo, checkDir func() error) (release func(), valid func() bool, err error) {
	if err := checkDir(); err != nil {
		return nil, nil, err
	}
	parent, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, QuotedCause(err)
	}
	parentValid := func() bool {
		current, err := parent.Stat()
		return err == nil && os.SameFile(info, current) && info.Mode() == current.Mode() && ownedConfigDir(current)
	}
	if err := checkDir(); !parentValid() || err != nil {
		_ = parent.Close()
		return nil, nil, combine(err, ErrGuardLost)
	}
	path := filepath.Join(dir, "wsb-setup.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if check := checkDir(); err != nil || check != nil {
		if file != nil {
			_ = file.Close()
		}
		_ = parent.Close()
		return nil, nil, combine(check, combine(ErrUnsafePath, QuotedCause(err)))
	}
	release = func() {
		_ = file.Close()
		_ = parent.Close()
	}
	valid = func() bool { return parentValid() && validConfigLockPath(file, dir, info) }
	bind := func() error {
		if err := checkDir(); err != nil {
			return err
		}
		if !valid() {
			return fmt.Errorf("%w: lock %q is unsafe or changed", ErrGuardLost, path)
		}
		return nil
	}
	fd := int(file.Fd())
	wait, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := bind(); err != nil {
			release()
			return nil, nil, err
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if err := bind(); err != nil {
				release()
				return nil, nil, err
			}
			return release, valid, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			release()
			return nil, nil, QuotedCause(err)
		}
		select {
		case <-wait.Done():
			release()
			return nil, nil, ErrBusyLock
		case <-ticker.C:
		}
	}
}
