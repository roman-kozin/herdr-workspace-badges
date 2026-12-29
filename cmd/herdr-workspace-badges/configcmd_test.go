package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

func fixtureConfigData() []byte {
	wrong := strings.Replace(markerFixtureRow("workspace"), `fg = "#4D9FFF" }`, `fg = "#123123" }`, 1)
	return []byte("# keep me\n[ui.sidebar.spaces]\nrows = [" + wrong + ", [\"branch\", \"git_status\"]]\n\n[ui.sidebar.agents]\nrows = [" + markerFixtureRow("machine", "workspace", "tab") + ", [\"agent\"]]\n")
}

func markerFixtureRow(trailing ...string) string {
	colors := [8]string{"#4D9FFF", "#43D17A", "#FF8C32", "#AE7AFF", "#FFD43B", "#FF62C0", "#20D9E5", "#FF5252"}
	tokens := []string{`"state_icon"`}
	for i, color := range colors {
		tokens = append(tokens, fmt.Sprintf(`{ token = "$wsb_%02d", fg = "%s" }`, i+1, color))
	}
	for _, name := range trailing {
		tokens = append(tokens, fmt.Sprintf("%q", name))
	}
	return "[" + strings.Join(tokens, ", ") + "]"
}

func fixtureEnv(t *testing.T, socket string) func(string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, fixtureConfigData(), 0600); err != nil {
		t.Fatal(err)
	}
	return func(key string) string {
		switch key {
		case "HERDR_CONFIG_PATH":
			return path
		case "HERDR_SOCKET_PATH":
			return socket
		}
		return ""
	}
}

func TestConfirmYESExact(t *testing.T) {
	for _, input := range []string{"YES\n", "YES\r\n"} {
		if err := confirmYES(strings.NewReader(input)); err != nil {
			t.Errorf("rejected %q: %v", input, err)
		}
	}
	for _, input := range []string{"yes\n", "YES ", " YES\n", "RESET\n", "", "NO\n", strings.Repeat("Y", 64) + "\n"} {
		if err := confirmYES(strings.NewReader(input)); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
	if err := confirmYES(strings.NewReader("YES")); err == nil {
		t.Error("EOF without newline must cancel")
	}
}

func TestRunConfigCommandResetupWritesAfterYes(t *testing.T) {
	env := fixtureEnv(t, "")
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "resetup",
		func(string) error { t.Error("resetup must not touch the API"); return nil },
		func(string) error { t.Error("resetup must not read the session"); return nil },
		setup.RealOps())
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(env("HERDR_CONFIG_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "# keep me") || !strings.Contains(text, `fg = "#4D9FFF"`) || strings.Contains(text, "#123123") {
		t.Fatalf("unexpected result:\n%s", text)
	}
	if !strings.Contains(out.String(), "RESTYLE ui.sidebar.spaces") {
		t.Fatalf("preview missing:\n%s", out.String())
	}
}

func TestRunConfigCommandPreviewIsStructuralAndOrdered(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	secret, customColor, overrideKey := "SECRET_ARBITRARY_VALUE", "#123456", "SECRET_OVERRIDE_KEY"
	data := []byte("# " + secret + "\n[ui.sidebar.spaces]\nrows = [[\"state_icon\", { token = \"$wsb_01\", fg = \"" + customColor + "\" }, \"" + secret + "\"], [\"branch\"]]\n\n[ui.sidebar.agents]\nrows = [[\"state_icon\", \"machine\"], [\"agent\"]]\n\n[ui.sidebar.agents.rows_by_agent]\n" + overrideKey + " = [[\"state_icon\", { token = \"$wsb_02\", fg = \"" + customColor + "\" }, \"tab\"]]\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	env := func(key string) string {
		if key == "HERDR_CONFIG_PATH" {
			return path
		}
		return ""
	}
	var out strings.Builder
	if err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "resetup", nil, nil, setup.RealOps()); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		fmt.Sprintf("Target config: %q", path),
		"before=$wsb_01@r1:t2", "after=$wsb_01@r1:t2",
		"WARNING: Resetup replaces custom marker styling",
		"Type YES to apply; anything else cancels; no config written:",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in output:\n%s", want, text)
		}
	}
	for _, leaked := range []string{secret, customColor, overrideKey, "rows =", "token ="} {
		if strings.Contains(text, leaked) {
			t.Errorf("preview disclosed %q:\n%s", leaked, text)
		}
	}
	targetAt := strings.Index(text, "Target config:")
	warningAt := strings.Index(text, "WARNING: Resetup")
	promptAt := strings.Index(text, "Type YES to apply")
	doneAt := strings.Index(text, "resetup: config updated.")
	if !(targetAt >= 0 && targetAt < warningAt && warningAt < promptAt && promptAt < doneAt) {
		t.Fatalf("wrong output order:\n%s", text)
	}
}

type failOnWriter struct {
	needle string
	buf    strings.Builder
}

func (w *failOnWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.needle) {
		return 0, errors.New("injected output failure")
	}
	return w.buf.Write(p)
}

func TestRunConfigCommandOutputFailurePreventsWrite(t *testing.T) {
	for _, failOn := range []string{"Target config:", "Type YES to apply"} {
		t.Run(failOn, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.toml")
			original := setup.StandardSkeleton()
			if err := os.WriteFile(path, original, 0600); err != nil {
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
			out := &failOnWriter{needle: failOn}
			err := runConfigCommand(strings.NewReader("YES\n"), out, func() bool { return true }, env, "setup",
				func(string) error { return nil }, func(string) error { return nil }, setup.RealOps())
			if err == nil || !strings.Contains(err.Error(), "no config written") {
				t.Fatalf("err=%v", err)
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil || string(got) != string(original) {
				t.Fatalf("config written after output failure: %v", readErr)
			}
		})
	}
}

func TestRunConfigCommandCancellationAndGuards(t *testing.T) {
	env := fixtureEnv(t, "/fake/socket")
	path := env("HERDR_CONFIG_PATH")
	if err := os.WriteFile(path, setup.StandardSkeleton(), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	var out strings.Builder
	preflights := 0
	preflight := func(string) error { preflights++; return nil }
	if err := runConfigCommand(strings.NewReader("no\n"), &out, func() bool { return true }, env, "setup", nil, preflight, setup.RealOps()); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("decline: %v", err)
	}
	if preflights != 1 {
		t.Errorf("preflight ran %d times before confirmation", preflights)
	}
	if err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return false }, env, "resetup", nil, nil, setup.RealOps()); err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("non-tty: %v", err)
	}
	noSocket := fixtureEnv(t, "")
	if err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, noSocket, "setup", nil, preflight, setup.RealOps()); err == nil || !strings.Contains(err.Error(), "HERDR_SOCKET_PATH") {
		t.Fatalf("setup without socket: %v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("cancelled or refused command wrote the config")
	}
}

func TestRunConfigCommandSetupPreflightOrderAndRefresh(t *testing.T) {
	env := fixtureEnv(t, "/fake/socket")
	var events []string
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "setup",
		func(string) error { events = append(events, "refresh"); return nil },
		func(string) error { events = append(events, "preflight"); return nil },
		setup.RealOps())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(events, ",") != "preflight,preflight,refresh" {
		t.Fatalf("event order=%v", events)
	}
	if !strings.Contains(out.String(), "session refreshed") {
		t.Fatalf("output:\n%s", out.String())
	}
}

func TestRunConfigCommandSetupFailsClosedOnPreflight(t *testing.T) {
	env := fixtureEnv(t, "/fake/socket")
	path := env("HERDR_CONFIG_PATH")
	before, _ := os.ReadFile(path)
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "setup", nil,
		func(string) error { return errors.New("protocol mismatch") }, setup.RealOps())
	if err == nil || !strings.Contains(err.Error(), "setup preflight failed; no config written") {
		t.Fatalf("err=%v", err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("preflight failure wrote the config")
	}
}

func TestRunConfigCommandSetupReportsRefreshFailureHonestly(t *testing.T) {
	env := fixtureEnv(t, "/fake/socket")
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "setup",
		func(string) error { return errors.New("endpoint refused") },
		func(string) error { return nil }, setup.RealOps())
	if err == nil || !strings.Contains(err.Error(), "config unchanged but session refresh failed") || !strings.Contains(err.Error(), "run Refresh manually") {
		t.Fatalf("err=%v", err)
	}
}

func TestRunConfigCommandMissingFileIsDistinct(t *testing.T) {
	dir := t.TempDir()
	env := func(key string) string {
		if key == "HERDR_CONFIG_PATH" {
			return filepath.Join(dir, "absent.toml")
		}
		return ""
	}
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "resetup", nil, nil, setup.RealOps())
	if err == nil || !strings.Contains(err.Error(), "only setup creates one") {
		t.Fatalf("resetup on missing file: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, "absent.toml")); !os.IsNotExist(statErr) {
		t.Fatal("resetup created the missing file")
	}
}

func TestRunConfigCommandSetupCreatesMissingFileAfterYes(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "created.toml")
	env := func(key string) string {
		switch key {
		case "HERDR_CONFIG_PATH":
			return path
		case "HERDR_SOCKET_PATH":
			return "/fake/socket"
		}
		return ""
	}
	var events []string
	var out strings.Builder
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "setup",
		func(string) error { events = append(events, "refresh"); return nil },
		func(string) error { events = append(events, "preflight"); return nil },
		setup.RealOps())
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Count(text, `$wsb_01`) != 2 || !strings.Contains(text, `"branch", "git_status"`) {
		t.Fatalf("created file lacks standard markers:\n%s", text)
	}
	if strings.Join(events, ",") != "preflight,preflight,refresh" {
		t.Fatalf("events=%v", events)
	}
	if !strings.Contains(out.String(), "Setup creates a missing config") || !strings.Contains(out.String(), "Type YES to apply") {
		t.Fatalf("setup consequences/prompt missing:\n%s", out.String())
	}
}

func TestConfigCommandQuotesFilesystemCauses(t *testing.T) {
	for _, phase := range []string{"preview", "stage", "rename"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config\n\x1b[31m.toml")
			if err := os.WriteFile(path, fixtureConfigData(), 0600); err != nil {
				t.Fatal(err)
			}
			env := func(key string) string {
				if key == "HERDR_CONFIG_PATH" {
					return path
				}
				return ""
			}
			ops := setup.RealOps()
			pathErr := &os.PathError{Op: "injected\n", Path: path, Err: os.ErrPermission}
			var cause error = pathErr
			switch phase {
			case "preview":
				ops.ReadFile = func(string) ([]byte, error) { return nil, pathErr }
			case "stage":
				ops.CreateTempIn = func(string, string) (*os.File, error) { return nil, pathErr }
			case "rename":
				linkErr := &os.LinkError{Op: "rename", Old: path + ".staged", New: path, Err: os.ErrPermission}
				cause = linkErr
				ops.Rename = func(string, string) error { return linkErr }
			}
			var out strings.Builder
			err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "resetup", nil, nil, ops)
			if !errors.Is(err, os.ErrPermission) || !errors.Is(err, cause) {
				t.Fatalf("original cause lost: %v", err)
			}
			if strings.ContainsAny(err.Error(), "\n\x1b") || !strings.Contains(err.Error(), fmt.Sprintf("%q", path)) {
				t.Fatalf("unsafe or unhelpful diagnostic: %q", err)
			}
			if strings.Contains(out.String(), "\x1b") || phase != "preview" && !strings.Contains(out.String(), fmt.Sprintf("%q", path)) {
				t.Fatalf("unsafe or missing preview: %q", out.String())
			}
		})
	}
}

func TestRunConfigCommandEmptyFileIsManual(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(path, []byte("\n"), 0600); err != nil {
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
	err := runConfigCommand(strings.NewReader("YES\n"), &out, func() bool { return true }, env, "setup", nil, func(string) error { return nil }, setup.RealOps())
	if err == nil || !strings.Contains(err.Error(), "empty config file") || !strings.Contains(err.Error(), "manual repair required") || !strings.Contains(err.Error(), "no config written") {
		t.Fatalf("err=%v", err)
	}
	before, _ := os.ReadFile(path)
	if string(before) != "\n" {
		t.Fatal("empty file was modified")
	}
}

func TestDispatchRejectsPluginInvocationForConfigCommands(t *testing.T) {
	env := map[string]string{"HERDR_PLUGIN_STATE_DIR": "private"}
	for _, command := range []string{"setup", "resetup"} {
		err := run([]string{"badges", command}, func(k string) string { return env[k] }, os.Getpid())
		if err == nil || !strings.Contains(err.Error(), "manual commands") {
			t.Errorf("%s: %v", command, err)
		}
	}
}
