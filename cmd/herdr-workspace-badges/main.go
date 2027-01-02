package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/roman-kozin/herdr-workspace-badges/internal/hook"
	"github.com/roman-kozin/herdr-workspace-badges/internal/popup"
	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

func pluginInvocation(env func(string) string) bool {
	for _, key := range []string{"HERDR_PLUGIN_ACTION_ID", "HERDR_PLUGIN_ENTRYPOINT_ID", "HERDR_PLUGIN_CONTEXT_JSON", "HERDR_PLUGIN_EVENT", "HERDR_PLUGIN_EVENT_JSON", "HERDR_PLUGIN_ID", "HERDR_PLUGIN_STATE_DIR", "HERDR_PLUGIN_CONFIG_DIR", "HERDR_PLUGIN_ROOT"} {
		if env(key) != "" {
			return true
		}
	}
	return false
}

func run(argv []string, env func(string) string, parent int) error {
	return runWithConfigIO(argv, env, parent, os.Stdin, os.Stderr, func() bool { return isTTY(os.Stdin.Fd()) }, prodOps)
}

func runWithConfigIO(argv []string, env func(string) string, parent int, in io.Reader, out io.Writer, tty func() bool, configOps func() (setup.Ops, error)) error {
	switch {
	case len(argv) == 2 && argv[1] == "change-badge":
		return hook.ChangeBadgeWithSetup(context.Background(), env, os.LookupEnv, parent)
	case len(argv) == 2 && argv[1] == "verify-setup":
		return hook.VerifySetupAction(context.Background(), env, os.LookupEnv, parent, os.Stdout)
	case len(argv) == 2 && argv[1] == "prepare-uninstall":
		return hook.PrepareUninstall(context.Background(), env, parent)
	case len(argv) == 2 && (argv[1] == "badge-picker" || argv[1] == "cleanup-result"):
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU, syscall.SIGPIPE)
		defer cancel()
		resize := make(chan os.Signal, 1)
		signal.Notify(resize, syscall.SIGWINCH)
		defer signal.Stop(resize)
		terminal := popup.NewTTY(ctx, os.Stdin, os.Stdout, resize)
		if argv[1] == "cleanup-result" {
			return hook.ShowCleanupResult(env, terminal)
		}
		return hook.RunPickerWithSetup(ctx, env, terminal, configOps)
	case len(argv) == 2 && argv[1] == "reset":
		if pluginInvocation(env) {
			return errors.New("Reset is a manual command, not a plugin invocation")
		}
		return runReset(os.Stdin, os.Stderr, func() bool { return isTTY(os.Stdin.Fd()) }, env("HERDR_SOCKET_PATH"))
	case len(argv) == 2 && (argv[1] == "setup" || argv[1] == "resetup"):
		if pluginInvocation(env) {
			return errors.New("Setup and resetup are manual commands, not plugin invocations")
		}
		ops, opsErr := configOps()
		if opsErr != nil {
			return setup.QuotedCause(opsErr)
		}
		return runManualConfig(in, out, tty, env, argv[1], ops)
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
		if !hook.ValidAction(env, argv[1]) {
			if argv[1] == "clear" {
				return errors.New("invalid Clear action context")
			}
			return errors.New("invalid Refresh action context")
		}
		// Both actions bound the whole operation and check peer identity on each RPC.
		if argv[1] == "clear" {
			return hook.Clear(context.Background(), env("HERDR_SOCKET_PATH"), parent, false)
		}
		return hook.Refresh(context.Background(), env("HERDR_SOCKET_PATH"), parent, env)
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
		if _, err := fmt.Fprintf(out, "Reset target: %q\nWorkspace roots: %d; pinned: %d\nAllocation: random (manual CLI)\nAll pins in this session will be removed. Type RESET to continue:\n", socket, roots, pins); err != nil {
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
