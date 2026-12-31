package hook

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const setupProofAction = "verify-setup"

var errSetupProof = errors.New("Setup could not verify the config target; use manual Setup")

type setupLog struct {
	ID      string `json:"log_id"`
	Plugin  string `json:"plugin_id"`
	Action  string `json:"action_id"`
	Event   *string
	Command []string
	Status  string
	Exit    *int `json:"exit_code"`
	Stdout  *string
	Stderr  *string
	Error   *string
}

func (l setupLog) matches(id string) bool {
	return l.ID == id && l.Plugin == popupPlugin && l.Action == setupProofAction && l.Event == nil &&
		slices.Equal(l.Command, []string{"./herdr-workspace-badges", setupProofAction})
}

func setupDigest(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

func (e *endpoint) setupSnapshot(ctx context.Context) error {
	s, err := e.snapshot(ctx)
	if err != nil {
		return err
	}
	if s.version != "0.9.5" {
		return errSetupProof
	}
	return nil
}

// verifySetup polls only the log returned by this invocation, on the pinned
// endpoint. No other successful Action is evidence for this candidate.
func (e *endpoint) verifySetup(ctx context.Context, digest string) error {
	if !setupDigest(digest) {
		return errSetupProof
	}
	if err := e.setupSnapshot(ctx); err != nil {
		return err
	}
	var invoked struct {
		Type string
		Log  setupLog
	}
	params := map[string]any{"plugin_id": popupPlugin, "action_id": setupProofAction,
		"context": map[string]string{"correlation_id": "wsb-setup:" + digest}}
	if err := e.rpc(ctx, "plugin.action.invoke", params, &invoked); err != nil {
		return err
	}
	id := invoked.Log.ID
	if invoked.Type != "plugin_action_invoked" || !popupID(id) || !invoked.Log.matches(id) {
		return errSetupProof
	}
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()
	for {
		var reply struct {
			Type string
			Logs []setupLog
		}
		if err := e.rpc(ctx, "plugin.log.list", map[string]any{"plugin_id": popupPlugin}, &reply); err != nil {
			return err
		}
		if reply.Type != "plugin_log_list" || reply.Logs == nil {
			return errSetupProof
		}
		var exact *setupLog
		for i := range reply.Logs {
			row := &reply.Logs[i]
			if row.ID != id {
				continue
			}
			if exact != nil || !row.matches(id) {
				return errSetupProof
			}
			exact = row
		}
		if exact == nil {
			return errSetupProof
		}
		if exact.Status != "running" {
			if exact.Status != "succeeded" || exact.Exit == nil || *exact.Exit != 0 || exact.Error != nil ||
				exact.Stdout == nil || *exact.Stdout != digest+"\n" || exact.Stderr == nil || *exact.Stderr != "" {
				return errSetupProof
			}
			return e.setupSnapshot(ctx)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
}
