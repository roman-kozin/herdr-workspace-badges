package hook

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"syscall"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/popup"
)

const uninstallAction = "prepare-uninstall"
const uninstallEntry = "cleanup-result"
const uninstallResultEnv = "WSB_CLEANUP_RESULT"

func PrepareUninstall(ctx context.Context, env func(string) string, parent int) error {
	var c struct {
		Source      string `json:"invocation_source"`
		Correlation string `json:"correlation_id"`
	}
	raw := env("HERDR_PLUGIN_CONTEXT_JSON")
	if env("HERDR_PLUGIN_ID") != popupPlugin || env("HERDR_PLUGIN_ENTRYPOINT_ID") != "" ||
		!ValidAction(env, uninstallAction) || decode([]byte(raw), &c) != nil || c.Source != "cli" || c.Correlation != "cli:plugin" {
		return errors.New("run prepare-uninstall explicitly from the Herdr CLI; it removes pins")
	}
	e, err := localEndpoint(env("HERDR_SOCKET_PATH"), parent)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	outcome := "failed"
	result := e.withLockedSnapshot(ctx, false, func(s snapshot) error {
		patches, warn := clearPlan(s, true)
		if warn {
			return errUnresolved
		}
		if len(patches) == 0 {
			return nil
		}
		outcome = "unconfirmed"
		return e.applyPlan(ctx, nil, s, func(snapshot) ([]patch, bool) { return patches, false }, false, false)
	})
	if result == nil {
		outcome = "verified"
	}
	// Display uses a separate bounded RPC after lock release, never rediscovery.
	// A broken mutation channel is not reopened to deliver a popup.
	display, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer stop()
	var reply struct{ Type string }
	err = e.rpc(display, "plugin.pane.open", map[string]any{
		"plugin_id": popupPlugin, "entrypoint": uninstallEntry, "placement": "popup",
		"env": map[string]string{uninstallResultEnv: outcome, "WSB_CLEANUP_PEER": strconv.Itoa(parent), "WSB_CLEANUP_SOCKET": cleanupSocketID(e)},
	}, &reply)
	if err != nil || reply.Type != "ok" {
		return fmt.Errorf("cleanup result: %s; result popup could not be confirmed; do not uninstall based on Action acceptance", outcome)
	}
	if result != nil {
		return fmt.Errorf("cleanup result: %s", outcome)
	}
	return nil
}

// ShowCleanupResult never writes session metadata. In particular opening the
// manifest entrypoint directly cannot initiate cleanup or delete pins.
func ShowCleanupResult(env func(string) string, tty popup.Terminal) error {
	if env("HERDR_PLUGIN_ID") != popupPlugin || env("HERDR_PLUGIN_ENTRYPOINT_ID") != uninstallEntry ||
		env("HERDR_PLUGIN_ACTION_ID") != "" || env("HERDR_PLUGIN_EVENT") != "" || env("HERDR_PLUGIN_EVENT_JSON") != "" {
		return errEvent
	}
	var lines []string
	outcome := env(uninstallResultEnv)
	if outcome == "verified" && !cleanupReadback(env) {
		outcome = "unconfirmed"
	}
	switch outcome {
	case "verified":
		lines = []string{"Cleanup verified for this session.", "A late hook can bring badges back.", "Repeat in each affected session before uninstall."}
	case "failed":
		lines = []string{"Cleanup refused; no deletion attempted.", "Inspect the session before uninstalling."}
	default:
		lines = []string{"Cleanup not confirmed; may be partial.", "Inspect the session before uninstalling."}
	}
	return popup.CleanupResult(tty, lines)
}

func cleanupSocketID(e endpoint) string {
	stat := e.inode.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

// The pane-open environment is a claim, not evidence that cleanup succeeded.
func cleanupReadback(env func(string) string) bool {
	peer, err := strconv.Atoi(env("WSB_CLEANUP_PEER"))
	if err != nil {
		return false
	}
	e, err := localEndpoint(env("HERDR_SOCKET_PATH"), peer)
	if err != nil || cleanupSocketID(e) != env("WSB_CLEANUP_SOCKET") {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, err := e.snapshot(ctx)
	if err != nil {
		return false
	}
	patches, warn := clearPlan(s, true)
	return !warn && len(patches) == 0
}
