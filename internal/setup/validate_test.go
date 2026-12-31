package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeValidator writes an executable stand-in for the native binary. It never
// invokes Herdr; each script only exercises one exit/output contract.
func fakeValidator(t *testing.T, script string) *NativeValidator {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fake-herdr")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	// Test boundary: the trust chain is injectable so fakes can run under
	// sticky temporary parents without weakening production TrustExecutable.
	return &NativeValidator{bin: bin, trust: func(p string) (string, error) { return p, nil }}
}

func nativeInput(t *testing.T, data []byte) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return physical
}

func validateBytes(t *testing.T, v *NativeValidator, data []byte) error {
	t.Helper()
	return v.ValidatePath(nativeInput(t, data))
}

func TestNativeValidatorExitContracts(t *testing.T) {
	cases := []struct {
		name, script string
		want         error
	}{
		{"clean zero", "exit 0\n", nil},
		{"diagnostics exit one", "echo 'config: issues found'\nexit 1\n", ErrInvalidTOML},
		{"usage exit two", "echo usage >&2\nexit 2\n", ErrValidatorUnavailable},
		{"other exit", "exit 3\n", ErrValidatorUnavailable},
		{"stdout overflow", "head -c 70000 /dev/zero | tr '\\0' 'a'\nexit 0\n", ErrValidatorUnavailable},
		{"killed by signal", "kill -TERM $$\n", ErrValidatorUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBytes(t, fakeValidator(t, tc.script), []byte(standard))
			if tc.want == nil {
				if err != nil {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if !errors.Is(err, tc.want) && !(tc.want == ErrValidatorUnavailable && err != nil) {
				t.Fatalf("err=%v want=%v", err, tc.want)
			}
		})
	}
}

func TestNativeValidatorTimeoutFailsClosed(t *testing.T) {
	v := fakeValidator(t, "sleep 7\nexit 0\n")
	err := validateBytes(t, v, []byte(standard))
	if !errors.Is(err, ErrValidatorUnavailable) {
		t.Fatalf("err=%v", err)
	}
}

func TestNativeValidatorChecksExactPathAndPrivateCwd(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(dir, "config")
	if err := os.Mkdir(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.toml")
	if err := os.WriteFile(configPath, []byte(standard), 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "seen")
	bin := filepath.Join(dir, "spy-herdr")
	script := "#!/bin/sh\nprintenv > \"" + marker + "\"\npwd > \"" + marker + ".pwd\"\ncat \"$HERDR_CONFIG_PATH\" > \"" + marker + ".data\"\nls -A \"$PWD\" > \"" + marker + ".ls\"\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	v := &NativeValidator{bin: bin, trust: func(p string) (string, error) { return p, nil }}
	physical, err := filepath.EvalSymlinks(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.ValidatePath(physical); err != nil {
		t.Fatal(err)
	}
	envData, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var checked string
	for _, line := range strings.Split(strings.TrimSpace(string(envData)), "\n") {
		if strings.HasPrefix(line, "HERDR_CONFIG_PATH=") {
			checked = strings.TrimPrefix(line, "HERDR_CONFIG_PATH=")
		}
	}
	if checked != physical {
		t.Fatalf("HERDR_CONFIG_PATH=%q, want exact physical path %q", checked, physical)
	}
	data, err := os.ReadFile(marker + ".data")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != standard {
		t.Fatal("native validator read different bytes")
	}
	pwdData, err := os.ReadFile(marker + ".pwd")
	if err != nil {
		t.Fatal(err)
	}
	pwd := strings.TrimSpace(string(pwdData))
	if !strings.HasPrefix(filepath.Base(pwd), "wsb-validate-") || pwd == configDir {
		t.Fatalf("cwd is not private: %q", pwd)
	}
	entries, err := os.ReadFile(marker + ".ls")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(entries)) != "" {
		t.Fatalf("private cwd contains a copied config: %q", entries)
	}
}

func TestNativeValidatorRejectsAbsentCandidate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.toml")
	if err := fakeValidator(t, "exit 0\n").ValidatePath(path); !errors.Is(err, ErrValidatorUnavailable) {
		t.Fatalf("absent candidate: %v", err)
	}
}

func TestNativeValidatorFailsClosedOnPathChange(t *testing.T) {
	for _, mode := range []string{"replace", "remove"} {
		t.Run(mode, func(t *testing.T) {
			path := nativeInput(t, []byte(standard))
			script := "rm -f \"$HERDR_CONFIG_PATH.old\"; exit 0\n"
			if mode == "replace" {
				script = "mv \"$HERDR_CONFIG_PATH\" \"$HERDR_CONFIG_PATH.old\"; printf replacement > \"$HERDR_CONFIG_PATH\"; exit 0\n"
			} else {
				script = "rm \"$HERDR_CONFIG_PATH\"; exit 0\n"
			}
			err := fakeValidator(t, script).ValidatePath(path)
			if !errors.Is(err, ErrValidatorUnavailable) {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestTrustExecutableRejectsWeakChains(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	groupWrite := filepath.Join(dir, "group-write-bin")
	if err := os.WriteFile(groupWrite, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWrite, 0770); err != nil {
		t.Fatal(err)
	}
	if _, err := TrustExecutable(groupWrite); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("group-writable binary trusted: %v", err)
	}
	missing := filepath.Join(dir, "absent")
	if _, err := TrustExecutable(missing); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("missing binary trusted: %v", err)
	}
	if _, err := TrustExecutable("relative/bin"); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("relative path trusted")
	}
	// No sticky/shared-root exception: a binary under a world-writable
	// ancestor such as /tmp must be rejected even when it is ours. Positive
	// proof of a clean production chain requires a live stand outside this
	// offline sandbox and is deliberately not simulated here.
	own := filepath.Join(dir, "own-bin")
	if err := os.WriteFile(own, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := TrustExecutable(own); err == nil && strings.Contains(os.TempDir(), "/tmp") {
		// Only meaningful where the temp root is sticky-writable; otherwise
		// acceptance would be correct and this assertion skipped.
		t.Fatalf("sticky ancestor accepted: %v", err)
	}
}

func TestNativeValidatorNeverAcceptsDiagnosticsAsSuccess(t *testing.T) {
	v := fakeValidator(t, "echo 'config: issues found'\necho 'private fragment'\nexit 1\n")
	err := validateBytes(t, v, []byte(standard))
	if !errors.Is(err, ErrInvalidTOML) {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "fragment") || strings.Contains(err.Error(), "issues") {
		t.Fatalf("diagnostic text leaked into error: %v", err)
	}
	// Clean exit zero with harmless output remains success per contract.
	clean := fakeValidator(t, "echo 'config: ok'\nexit 0\n")
	if err := validateBytes(t, clean, []byte(standard)); err != nil {
		t.Fatalf("clean validator rejected: %v", err)
	}
}
