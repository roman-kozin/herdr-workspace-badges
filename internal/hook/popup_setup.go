package hook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
	"github.com/roman-kozin/herdr-workspace-badges/internal/popup"
	"github.com/roman-kozin/herdr-workspace-badges/internal/setup"
)

func VerifySetupAction(ctx context.Context, env func(string) string, lookup func(string) (string, bool), parent int, out io.Writer) error {
	var c struct {
		Correlation string `json:"correlation_id"`
	}
	raw := env("HERDR_PLUGIN_CONTEXT_JSON")
	if env("HERDR_PLUGIN_ID") != popupPlugin || env("HERDR_PLUGIN_ENTRYPOINT_ID") != "" || !ValidAction(env, setupProofAction) || len(raw) > 1<<20 || decode([]byte(raw), &c) != nil {
		return errSetupProof
	}
	digest, ok := strings.CutPrefix(c.Correlation, "wsb-setup:")
	if !ok || !setupDigest(digest) {
		return errSetupProof
	}
	e, err := localEndpoint(env("HERDR_SOCKET_PATH"), parent)
	if err != nil {
		return errSetupProof
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if e.setupSnapshot(ctx) != nil {
		return errSetupProof
	}
	path, err := setup.ServerConfigPath(lookup)
	if err != nil {
		return errSetupProof
	}
	p, err := setup.PlanPopup(path, setup.RealOps())
	if err != nil || p.Digest != digest || e.setupSnapshot(ctx) != nil {
		return errSetupProof
	}
	_, err = fmt.Fprintln(out, p.Digest)
	return err
}

func showSetupError(tty popup.Terminal, lines ...string) error {
	_, err := popup.SetupPrompt(tty, lines, false)
	return err
}

func (s *PopupSession) checkSetup(ctx context.Context, digest string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := s.endpoint.verifySetup(ctx, digest); err != nil {
		return err
	}
	current, err := s.endpoint.snapshot(ctx)
	if err != nil {
		return err
	}
	if current.version != "0.9.5" || !s.binding.matches(current) || !equal(s.expected, current) {
		return errStale
	}
	return nil
}

// runSetup returns ready only on entry with already configured rows. A
// successful setup returns false, closing the popup without entering picker.
func sharesAllocationTarget(target, dir string) bool {
	if !strings.EqualFold(filepath.Base(target), "config.toml") || !filepath.IsAbs(dir) {
		return false
	}
	plugin, e1 := os.Stat(dir)
	herdr, e2 := os.Stat(filepath.Dir(target))
	return e1 == nil && e2 == nil && os.SameFile(plugin, herdr)
}

func (s *PopupSession) runSetup(ctx context.Context, tty popup.Terminal, configOps func() (setup.Ops, error), allocationDir string) (bool, error) {
	const manual = "Use manual Setup; no changes made."
	if sharesAllocationTarget(s.binding.Config, allocationDir) {
		return false, showSetupError(tty, "Herdr and plugin allocation configs must be separate.")
	}
	p, err := setup.PlanPopup(s.binding.Config, setup.RealOps())
	if err != nil || s.checkSetup(ctx, p.Digest) != nil {
		return false, showSetupError(tty, "Config target or rows could not be verified.", manual)
	}
	if p.Ready {
		return true, nil
	}
	lines := []string{"Add badge markers to sidebar rows.", "Keep your existing settings."}
	if p.Info == nil {
		lines = append(lines, "Create the Herdr config file.")
	}
	switch p.Shortcut {
	case setup.ShortcutAdd:
		lines = append(lines, "Add the Change Badge shortcut: prefix+f12.")
	case setup.ShortcutPreserve:
		lines = append(lines, "Keep your existing Change Badge shortcut.")
	default:
		lines = append(lines, "Shortcut skipped: prefix+f12 not verified free.")
	}
	lines = append(lines, "Refresh badges and reload this session.")
	apply, err := popup.SetupPrompt(tty, lines, true)
	if err != nil || !apply {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	current, err := setup.PlanPopup(s.binding.Config, setup.RealOps())
	if err != nil {
		return false, showSetupError(tty, "Config changed and cannot be verified.", manual)
	}
	if current.Digest != p.Digest {
		return false, showSetupError(tty, "Config changed; Setup did not apply.", "Invoke Change Badge again.")
	}
	if s.checkSetup(ctx, p.Digest) != nil {
		return false, showSetupError(tty, "Config target changed after preview.", manual)
	}
	ops, err := configOps()
	if err != nil {
		return false, showSetupError(tty, "Native config validation unavailable.", manual)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	ops.BeforePublish = func() error {
		if sharesAllocationTarget(s.binding.Config, allocationDir) {
			return errStale
		}
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		current, err := s.endpoint.snapshot(ctx)
		if err != nil {
			return err
		}
		if current.version != "0.9.5" || !s.binding.matches(current) {
			return errStale
		}
		var allocationErr error
		if _, warn := planWithChoice(current, nil, badges.Change{Action: badges.Reconcile}, nil, func() (bool, error) {
			if s.endpoint.allocation == nil {
				return false, nil
			}
			mode, err := s.endpoint.allocation()
			allocationErr = err
			return mode, err
		}); warn {
			if allocationErr != nil {
				return allocationErr
			}
			return errUnresolved
		}
		return nil
	}
	if _, err := p.Apply(ops); err != nil {
		switch {
		case errors.Is(err, setup.ErrRollbackHeld), errors.Is(err, setup.ErrGuardLost), errors.Is(err, setup.ErrPostValidateDrift):
			return false, showSetupError(tty, "Config update or rollback not confirmed.", "Inspect the config before retrying.")
		case err == errAllocation:
			return false, showSetupError(tty, "Invalid or unavailable plugin allocation config.", "Check plugin config.toml before retrying.")
		case errors.Is(err, errAllocation):
			return false, showSetupError(tty, "Allocation config refused; cleanup not confirmed.", "Inspect the config and temporary files before retrying.")
		default:
			return false, showSetupError(tty, "Config update did not complete.", "Refresh and reload were not attempted.")
		}
	}
	return false, s.finishSetup(ctx, tty, p)
}

func (s *PopupSession) finishSetup(ctx context.Context, tty popup.Terminal, p setup.PopupPlan) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	current, published, err := p.Target.Read(setup.RealOps())
	if err != nil || !bytes.Equal(current, p.Candidate) {
		return showSetupError(tty, "Config written, but changed afterward.", "Refresh and reload were not attempted.")
	}
	err = s.endpoint.withLockedSnapshot(ctx, false, func(current snapshot) error {
		if current.version != "0.9.5" || !s.binding.matches(current) {
			return errStale
		}
		return s.endpoint.reconcile(ctx, nil, current)
	})
	if err != nil {
		if errors.Is(err, errAllocation) {
			return showSetupError(tty, "Config written; Refresh refused allocation config.", "Check plugin config.toml; reload was not attempted.")
		}
		return showSetupError(tty, "Config written; Refresh did not complete.", "Reload was not attempted.")
	}
	current, info, err := p.Target.Read(setup.RealOps())
	if err != nil || !os.SameFile(info, published) || !bytes.Equal(current, p.Candidate) {
		return showSetupError(tty, "Refreshed, but the config changed.", "Reload was not attempted.")
	}
	var reply struct {
		Type, Status string
		Diagnostics  []string
	}
	err = s.endpoint.rpc(ctx, "server.reload_config", struct{}{}, &reply)
	if err != nil || reply.Type != "config_reload" || reply.Diagnostics == nil {
		return showSetupError(tty, "Config written; Refresh completed.", "Reload outcome unknown.")
	}
	switch reply.Status {
	case "applied":
		after, info, err := p.Target.Read(setup.RealOps())
		if err != nil || !os.SameFile(info, published) || !bytes.Equal(after, p.Candidate) {
			return showSetupError(tty, "Herdr reloaded, but the config changed.", "Inspect the config before retrying.")
		}
		return nil
	case "partial":
		return showSetupError(tty, "Config written; Refresh completed.", "Herdr reported a partial reload.")
	case "failed":
		return showSetupError(tty, "Config written; Refresh completed.", "Herdr reported that reload failed.")
	default:
		return showSetupError(tty, "Config written; Refresh completed.", "Reload outcome unknown.")
	}
}
