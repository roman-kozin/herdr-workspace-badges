package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"

	"github.com/roman-kozin/herdr-workspace-badges/internal/hook"
	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

// confirmYES accepts only the exact YES line with LF or CRLF; anything else,
// including EOF, cancels without any write.
func confirmYES(in io.Reader) error {
	line, err := bufio.NewReaderSize(in, 64).ReadSlice('\n')
	if err != nil || string(line) != "YES\n" && string(line) != "YES\r\n" {
		return errors.New("confirmation cancelled; no config written")
	}
	return nil
}

// prodOps wires the structural guard plus the trusted native validator.
// Resolution is fail closed: without a proven clean executable no write may
// proceed, and the native check itself runs per candidate at publish time.
func prodOps() (setup.Ops, error) {
	ops := setup.RealOps()
	bin, err := exec.LookPath("herdr")
	if err != nil {
		return setup.Ops{}, errors.New("native validator unavailable: herdr executable not found; manual repair required")
	}
	physical, err := setup.TrustExecutable(bin)
	if err != nil {
		return setup.Ops{}, errors.New("native validator unavailable: herdr executable failed the trust chain; manual repair required")
	}
	native, err := setup.NewNativeValidator(physical)
	if err != nil {
		return setup.Ops{}, errors.New("native validator unavailable; manual repair required")
	}
	ops.Validate = func(path string, data []byte) error {
		if err := setup.ValidateCandidate(data); err != nil {
			return err
		}
		return native.ValidatePath(path)
	}
	return ops, nil
}

func runManualConfig(in io.Reader, out io.Writer, tty func() bool, env func(string) string, command string, ops setup.Ops) error {
	var session hook.SetupSession
	return runConfigCommand(in, out, tty, env, command, session.Refresh, session.Preflight, ops)
}

func showPreview(out io.Writer, command, path string, lines []string, changed bool) error {
	fail := func(err error) error {
		return fmt.Errorf("%s could not display the preview; no config written: %w", command, setup.QuotedCause(err))
	}
	if _, err := fmt.Fprintf(out, "Target config: %q\n", path); err != nil {
		return fail(err)
	}
	for _, line := range lines {
		if _, err := fmt.Fprintln(out, line); err != nil {
			return fail(err)
		}
	}
	if !changed {
		return nil
	}
	if command == "setup" {
		_, err := fmt.Fprintln(out, "Setup creates a missing config, adds standard markers only to proven standard layouts, keeps existing custom layouts, and refreshes the original Herdr session after the config step.")
		if err != nil {
			return fail(err)
		}
	} else {
		_, err := fmt.Fprintln(out, "WARNING: Resetup replaces custom marker styling and placement with the standard palette; non-marker TOML bytes are preserved.")
		if err != nil {
			return fail(err)
		}
	}
	return nil
}

func showPrompt(out io.Writer, command string) error {
	if _, err := fmt.Fprintln(out, "Type YES to apply; anything else cancels; no config written:"); err != nil {
		return fmt.Errorf("%s could not display the confirmation prompt; no config written: %w", command, setup.QuotedCause(err))
	}
	return nil
}

// runConfigCommand implements the manual Setup/resetup flow: resolve, read,
// preview, Setup-only session preflight, exact YES on a real terminal, a
// second preflight after YES and before any change, then the safe write.
// Setup refreshes only the original endpoint even after a no-op; resetup
// never reads the socket and performs no API, metadata or pin access.
func runConfigCommand(in io.Reader, out io.Writer, tty func() bool, env func(string) string, command string, refresh func(string) error, preflight func(string) error, ops setup.Ops) error {
	if command != "setup" && command != "resetup" {
		return errors.New("unknown config command")
	}
	if !tty() {
		return fmt.Errorf("%s requires a terminal on stdin; no config written", command)
	}
	socket := ""
	if command == "setup" {
		socket = env("HERDR_SOCKET_PATH")
		if socket == "" {
			return errors.New("Setup requires HERDR_SOCKET_PATH to refresh the session; no config written")
		}
	}
	path, err := setup.ConfigPath(env2Lookup(env))
	if err != nil {
		return err
	}
	target, err := setup.ResolveConfig(path)
	if err != nil {
		return err
	}
	data, previewInfo, readErr := target.Read(ops)
	mode := setup.ModeResetup
	if command == "setup" {
		mode = setup.ModeSetup
	}
	creating := false
	if errors.Is(readErr, fs.ErrNotExist) && !errors.Is(readErr, setup.ErrDrift) && !errors.Is(readErr, setup.ErrGuardLost) {
		if command != "setup" {
			return fmt.Errorf("%s found no config file %q; only setup creates one; review the target directory manually before creating it", command, path)
		}
		creating = true
		data = setup.StandardSkeleton()
	} else if readErr != nil {
		return fmt.Errorf("%s could not read the config file %q: %w; no config written; review the file manually", command, path, readErr)
	} else if len(bytes.TrimSpace(data)) == 0 {
		return fmt.Errorf("%s found an empty config file %q; manual repair required; no config written", command, path)
	}
	candidate, lines, err := setup.Preview(data, mode)
	if err != nil {
		return fmt.Errorf("%s refused the config %q: %w; no config written; review the file manually against the standard layout before retrying", command, path, err)
	}
	changed := !bytes.Equal(candidate, data)
	if err := showPreview(out, command, path, lines, changed); err != nil {
		return err
	}
	if command == "setup" {
		if err := preflight(socket); err != nil {
			return fmt.Errorf("setup preflight failed; no config written: %w", setup.QuotedCause(err))
		}
	}
	if changed {
		if err := showPrompt(out, command); err != nil {
			return err
		}
		if err := confirmYES(in); err != nil {
			return err
		}
	}
	if command == "setup" {
		if err := preflight(socket); err != nil {
			return fmt.Errorf("setup re-preflight failed; no config written: %w", setup.QuotedCause(err))
		}
	}
	var result setup.Result
	if creating {
		result, err = target.ApplyCreate(candidate, ops)
	} else {
		result, err = target.Apply(previewInfo, data, ops, mode)
	}
	if err != nil {
		return err
	}
	if result.NoOp {
		if _, err := fmt.Fprintln(out, command+": no changes needed."); err != nil {
			return fmt.Errorf("%s: no config written; result output failed: %w", command, setup.QuotedCause(err))
		}
	} else {
		if _, err := fmt.Fprintln(out, command+": config updated."); err != nil {
			return fmt.Errorf("%s: config step finished; result output failed: %w", command, setup.QuotedCause(err))
		}
	}
	if command == "setup" {
		tomlResult := "unchanged"
		if !result.NoOp {
			tomlResult = "written"
		}
		if err := refresh(socket); err != nil {
			return fmt.Errorf("%s: config %s but session refresh failed; run Refresh manually for the original session: %w", command, tomlResult, setup.QuotedCause(err))
		}
		if _, err := fmt.Fprintln(out, "setup: session refreshed. Allocation: random (manual CLI)."); err != nil {
			return fmt.Errorf("setup: session refreshed; output failed: %w", setup.QuotedCause(err))
		}
	}
	return nil
}

func env2Lookup(env func(string) string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value := env(key)
		return value, value != ""
	}
}
