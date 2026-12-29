package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Gap #1: a SyncDir failure after a successful create Link must report an
// honest partial result, still run safe validation when the file is preserved,
// never report success, and never overwrite an external change.
func TestApplyCreateSyncDirFailureIsHonestPartial(t *testing.T) {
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
	realSyncDir := ops.SyncDir
	syncCalls := 0
	ops.SyncDir = func(d string) error {
		syncCalls++
		if syncCalls == 1 { // the pre-publish SyncDir after Link
			return errors.New("injected syncdir failure")
		}
		return realSyncDir(d)
	}
	_, err = ApplyCreate(path, candidate, ops)
	if err == nil || !strings.Contains(err.Error(), "directory sync failed") {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(err.Error(), "created and validated") {
		t.Fatalf("error does not confirm validation ran on the preserved file: %v", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || !equalBytes(got, candidate) {
		t.Fatalf("published file lost or changed: %v", readErr)
	}
}

// A failing native validator combined with a SyncDir failure must still run
// validation on the partial path, remove our own file, and report an error
// without claiming success.
func TestApplyCreateFailingValidatorWithSyncDirFailureRemovesOwnFile(t *testing.T) {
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
	ops.SyncDir = func(string) error { return errors.New("injected syncdir failure") }
	ops.Validate = validatorFlip(ValidateCandidate, 2)
	_, err = ApplyCreate(path, candidate, ops)
	if err == nil || !strings.Contains(err.Error(), "our own file removed") {
		t.Fatalf("err=%v", err)
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Fatal("created file was not removed after validation failure")
	}
}

func TestApplyCreateSyncDirFailureDoesNotOverwriteExternalChange(t *testing.T) {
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
	ops.SyncDir = func(d string) error {
		if err := os.WriteFile(path, []byte("# external\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return errors.New("injected syncdir failure")
	}
	_, err = ApplyCreate(path, candidate, ops)
	if err == nil || !strings.Contains(err.Error(), "not confirmed as ours") {
		t.Fatalf("err=%v", err)
	}
	got, _ := os.ReadFile(path)
	if !strings.Contains(string(got), "# external") {
		t.Fatal("external change was overwritten")
	}
}

// Gap #2: a retained backup must be reported with safely quoted target and
// backup paths plus a concrete manual step, without leaking content.
func TestRetentionErrorNamesTargetAndBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	data := fixtureConfig(t)
	writeFile(t, path, data, 0600)
	ops := RealOps()
	ops.Validate = validatorFlip(ValidateCandidate, 2)
	realRead := ops.ReadFile
	ops.ReadFile = func(p string) ([]byte, error) {
		b, err := realRead(p)
		if err == nil && filepath.Base(p) == filepath.Base(path) && !strings.Contains(string(b), "#123123") {
			return append(append([]byte{}, b...), 'x'), nil
		}
		return b, err
	}
	_, err := applyFixture(t, path, data, ops)
	if !errors.Is(err, ErrRollbackHeld) {
		t.Fatalf("err=%v", err)
	}
	msg := err.Error()
	physical, statErr := filepath.EvalSymlinks(path)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if !strings.Contains(msg, strconv.Quote(physical)) || !strings.Contains(msg, "wsb-backup") {
		t.Fatalf("retention error missing quoted target/backup: %s", msg)
	}
	if !strings.Contains(msg, "manual recovery") {
		t.Fatalf("retention error missing manual step: %s", msg)
	}
	if strings.Contains(msg, "#123123") {
		t.Fatal("retention error leaked configuration content")
	}
}
