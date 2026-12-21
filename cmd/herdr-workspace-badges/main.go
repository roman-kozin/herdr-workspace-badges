package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/roman-kozin/herdr-workspace-badges/internal/hook"
)

func pluginInvocation(env func(string) string) bool {
	for _, key := range []string{"HERDR_PLUGIN_ACTION_ID", "HERDR_PLUGIN_CONTEXT_JSON", "HERDR_PLUGIN_EVENT", "HERDR_PLUGIN_EVENT_JSON", "HERDR_PLUGIN_ID", "HERDR_PLUGIN_STATE_DIR", "HERDR_PLUGIN_CONFIG_DIR", "HERDR_PLUGIN_ROOT"} {
		if env(key) != "" {
			return true
		}
	}
	return false
}

func run(argv []string, env func(string) string, parent int) error {
	switch {
	case len(argv) == 2 && argv[1] == "reset":
		if pluginInvocation(env) {
			return errors.New("Reset is a manual command, not a plugin invocation")
		}
		return runReset(os.Stdin, os.Stderr, func() bool { return isTTY(os.Stdin.Fd()) }, env("HERDR_SOCKET_PATH"))
	case len(argv) == 2 && argv[1] == "doctor":
		return runDoctor(os.Stdout, env, os.LookupEnv, parent)
	case len(argv) == 1:
		return hook.Run(env)
	case (len(argv) == 2 || len(argv) == 3 && argv[2] == "--all") && argv[1] == "clear":
		if !pluginInvocation(env) {
			return hook.ClearCLI(context.Background(), env("HERDR_SOCKET_PATH"), len(argv) == 3)
		}
		if len(argv) != 2 {
			return errors.New("invalid Clear action context")
		}
		fallthrough
	case len(argv) == 2 && argv[1] == "refresh":
		var invocation struct {
			Correlation string `json:"correlation_id"`
		}
		raw := env("HERDR_PLUGIN_CONTEXT_JSON")
		if env("HERDR_PLUGIN_ACTION_ID") != argv[1] || env("HERDR_PLUGIN_EVENT") != "" ||
			len(raw) > 1<<20 || json.Unmarshal([]byte(raw), &invocation) != nil || invocation.Correlation == "" {
			if argv[1] == "clear" {
				return errors.New("invalid Clear action context")
			}
			return errors.New("invalid Refresh action context")
		}
		// Both actions bound the whole operation and check peer identity on each RPC.
		if argv[1] == "clear" {
			return hook.Clear(context.Background(), env("HERDR_SOCKET_PATH"), parent, false)
		}
		return hook.Refresh(context.Background(), env("HERDR_SOCKET_PATH"), parent)
	default:
		return errors.New("expected a Herdr hook, Refresh/Clear action, doctor, clear [--all], or reset")
	}
}

func resetConfirmation(in io.Reader) error {
	line, err := bufio.NewReaderSize(in, 64).ReadSlice('\n')
	if err != nil || string(line) != "RESET\n" && string(line) != "RESET\r\n" {
		return errors.New("Reset cancelled; no metadata written")
	}
	return nil
}

func runReset(in io.Reader, out io.Writer, ttyCheck func() bool, socket string) error {
	if !ttyCheck() {
		return errors.New("Reset requires a terminal on stdin; no metadata written")
	}
	changed, err := hook.ResetCLI(context.Background(), socket, func(roots, pins int) error {
		if _, err := fmt.Fprintf(out, "Reset target: %q\nWorkspace roots: %d; pinned: %d\nAll pins in this session will be removed. Type RESET to continue:\n", socket, roots, pins); err != nil {
			return errors.New("could not display Reset confirmation; no metadata written")
		}
		return resetConfirmation(in)
	})
	if err != nil {
		return err
	}
	if changed {
		fmt.Fprintln(out, "Reset complete.")
	} else {
		fmt.Fprintln(out, "Reset complete: no changes needed.")
	}
	return nil
}

func main() {
	if err := run(os.Args, os.Getenv, os.Getppid()); err != nil {
		fmt.Fprintln(os.Stderr, "badges:", err)
		os.Exit(1)
	}
}
