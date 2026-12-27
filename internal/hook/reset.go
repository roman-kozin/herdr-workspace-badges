package hook

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

// ResetCLI asks for confirmation only after a read-only, valid preflight.
// A false result with no error means the confirmed plan had no changes.
func ResetCLI(ctx context.Context, socket string, confirm func(roots, pins int) error) (bool, error) {
	preflight, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	e, err := localEndpoint(socket, os.Getpid())
	if err != nil {
		return false, err
	}
	conn, err := e.connect(preflight, true)
	if err != nil {
		return false, err
	}
	conn.Close()
	expected, err := e.snapshot(preflight)
	if err != nil {
		return false, fmt.Errorf("Reset preflight snapshot: %w", err)
	}
	// Refresh validates the old ownership and the same projection capacities
	// without invoking the Reset calculation before confirmation.
	if _, warn := plan(expected, nil); warn {
		return false, errUnresolved
	}
	roots, _ := workspaceRoots(expected)
	count, pins := 0, 0
	for id, root := range roots {
		if id != root {
			continue
		}
		count++
		if a, ok := parseState(expected.spaces[id].Tokens[stateKey]); ok && a.Mode == badges.Pinned {
			pins++
		}
	}
	if err := preflight.Err(); err != nil {
		return false, err
	}
	cancel()
	if err := confirm(count, pins); err != nil {
		return false, err
	}

	writer, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	if err := e.check(); err != nil {
		return false, err
	}
	changed := false
	err = e.withLockedSnapshot(writer, false, func(s snapshot) error {
		if !equal(expected, s) {
			return fmt.Errorf("Reset snapshot changed after preflight; run reset again: %w", errStale)
		}
		return e.applyPlan(writer, nil, s, func(s snapshot) ([]patch, bool) {
			patches, warn := planAssignments(s, nil, badges.Change{Action: badges.Reset, Confirmed: true})
			changed = len(patches) != 0
			return patches, warn
		}, true, false)
	})
	return changed && err == nil, err
}
