package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

// Gap #3: refusals raised before the preview must name the target safely and
// give a concrete manual instruction, without leaking content.
func TestRunConfigCommandRefusalBeforePreviewNamesTarget(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		data       []byte
	}{
		{"empty", "empty config file", []byte("\n")},
		{"ambiguous", "refused the config", []byte("[broken")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			env := func(key string) string {
				if key == "HERDR_CONFIG_PATH" {
					return path
				}
				return ""
			}
			var out strings.Builder
			err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "resetup", nil, nil, setup.RealOps())
			if err == nil {
				t.Fatal("expected refusal")
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.want) {
				t.Errorf("missing %q in %q", tc.want, msg)
			}
			if !strings.Contains(msg, `"`+path+`"`) {
				t.Errorf("missing quoted target in %q", msg)
			}
			if !strings.Contains(msg, "manual") {
				t.Errorf("missing manual instruction in %q", msg)
			}
		})
	}
}

// Gap #3: a resetup refusal for a missing config names the target safely and
// gives a manual instruction.
func TestRunConfigCommandMissingResetupNamesTargetAndManual(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "absent.toml")
	env := func(key string) string {
		if key == "HERDR_CONFIG_PATH" {
			return path
		}
		return ""
	}
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "resetup", nil, nil, setup.RealOps())
	if err == nil {
		t.Fatal("expected refusal for missing config")
	}
	msg := err.Error()
	if !strings.Contains(msg, `"`+path+`"`) {
		t.Errorf("missing quoted target in %q", msg)
	}
	if !strings.Contains(msg, "manual") {
		t.Errorf("missing manual instruction in %q", msg)
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		t.Fatal("resetup created the missing file")
	}
}

// Gap #4: the TOML outcome (written vs unchanged) must be distinguishable from
// a Refresh failure, with a recommendation to run Refresh.
func TestRunConfigCommandDistinguishesTomlFromRefreshFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		data        []byte
		wantToml    string
		noOp        bool
		preflightOK bool
	}{
		{"written", setup.StandardSkeleton(), "config written", false, true},
		{"unchanged", fixtureConfigData(), "config unchanged", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			env := func(key string) string {
				switch key {
				case "HERDR_CONFIG_PATH":
					return path
				case "HERDR_SOCKET_PATH":
					return "/fake/socket"
				}
				return ""
			}
			var out strings.Builder
			err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "setup",
				func(string) error { return errors.New("endpoint refused") },
				func(string) error { return nil },
				setup.RealOps())
			if err == nil || !strings.Contains(err.Error(), tc.wantToml) || !strings.Contains(err.Error(), "session refresh failed") || !strings.Contains(err.Error(), "run Refresh manually") {
				t.Fatalf("err=%v", err)
			}
		})
	}
}
