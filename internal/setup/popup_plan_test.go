package setup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPopupPlanProofAndShortcut(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	ops := RealOps()
	missing, err := PlanPopup(path, ops)
	if err != nil || missing.Ready || missing.Shortcut != ShortcutAdd {
		t.Fatalf("missing: %+v %v", missing, err)
	}
	original := append(StandardSkeleton(), []byte("\n[[keys.command]]\nkey = ['prefix+f12']\ncommand = 'custom'\n")...)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	planned, err := PlanPopup(path, ops)
	if err != nil || planned.Ready || planned.Shortcut != ShortcutSkip || planned.Digest == missing.Digest || !bytes.Contains(planned.Candidate, []byte("command = 'custom'")) {
		t.Fatalf("custom keys: %+v %v", planned, err)
	}
	denied := errors.New("peer changed")
	ops.BeforePublish = func() error { return denied }
	if _, err := planned.Apply(ops); !errors.Is(err, denied) {
		t.Fatalf("publish: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("changed on refusal: %v", err)
	}
	ops.BeforePublish = nil
	if _, err := planned.Apply(ops); err != nil {
		t.Fatal(err)
	}
	ready, err := PlanPopup(path, ops)
	if err != nil || !ready.Ready || ready.Shortcut != "" || !bytes.Equal(ready.Candidate, planned.Candidate) {
		t.Fatalf("ready: %+v %v", ready, err)
	}
}

func TestServerConfigPathRejectsExplicitUnsafeSelector(t *testing.T) {
	for _, value := range []string{"", "relative", "/tmp/../config.toml"} {
		env := map[string]string{"HERDR_CONFIG_PATH": value, "HOME": "/home/example"}
		if _, err := ServerConfigPath(func(key string) (string, bool) { v, ok := env[key]; return v, ok }); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("%q: %v", value, err)
		}
	}
}
