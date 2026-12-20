package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/roman-kozin/herdr-workspace-badges/internal/hook"
)

func run(argv []string, env func(string) string, parent int) error {
	switch {
	case len(argv) == 2 && argv[1] == "doctor":
		return runDoctor(os.Stdout, env, os.LookupEnv, parent)
	case len(argv) == 1:
		return hook.Run(env)
	case (len(argv) == 2 || len(argv) == 3 && argv[2] == "--all") && argv[1] == "clear":
		plugin := false
		for _, key := range []string{"HERDR_PLUGIN_ACTION_ID", "HERDR_PLUGIN_CONTEXT_JSON", "HERDR_PLUGIN_EVENT", "HERDR_PLUGIN_EVENT_JSON", "HERDR_PLUGIN_ID", "HERDR_PLUGIN_STATE_DIR", "HERDR_PLUGIN_CONFIG_DIR", "HERDR_PLUGIN_ROOT"} {
			plugin = plugin || env(key) != ""
		}
		if !plugin {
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
		return errors.New("expected a Herdr hook, Refresh/Clear action, doctor, or clear [--all]")
	}
}

func main() {
	if err := run(os.Args, os.Getenv, os.Getppid()); err != nil {
		fmt.Fprintln(os.Stderr, "badges:", err)
		os.Exit(1)
	}
}
