package hook

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/roman-kozin/herdr-workspace-badges/internal/badges"
)

var errUnresolved = errors.New("unresolved assignment, projection, role or token capacity; skipped disputed data")
var errStale = errors.New("metadata or membership changed before patch")

// Run handles one invocation. Errors contain only fixed diagnostics, not wire
// messages, IDs, paths, context contents or token values.
func Run(env func(string) string) error { return run(env, os.Getppid()) }

func run(env func(string) string, parent int) error {
	return runWithYield(env, parent, yieldCreation)
}

func yieldCreation(ctx context.Context) {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func runWithYield(env func(string) string, parent int, yield func(context.Context)) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	event, err := invocation(env)
	if err != nil {
		return err
	}
	path := env("HERDR_SOCKET_PATH")
	e, err := localEndpoint(path, parent)
	if err != nil {
		return err
	}
	e.allocation = managedAllocation(env)
	if event.name == "startup" {
		return e.withLockedSnapshot(ctx, true, func(s snapshot) error { return e.reconcile(ctx, &event, s) })
	}
	dir := filepath.Dir(path)
	var pending space
	var lockIdentity os.FileInfo
	inspect := func(check func(snapshot) error) error {
		held, err := lock(ctx, dir, path)
		if err != nil {
			return err
		}
		defer held.Close()
		info, err := held.Stat()
		if err != nil || lockIdentity != nil && !os.SameFile(lockIdentity, info) {
			return errors.New("unsafe or busy session lock")
		}
		lockIdentity = info
		e.guard = held.valid
		s, err := e.snapshot(ctx)
		if err != nil {
			return fmt.Errorf("snapshot: %w", err)
		}
		return check(s)
	}
	err = inspect(func(s snapshot) error {
		pending = pendingCreation(s, event)
		if pending.ID != "" {
			return nil
		}
		return e.reconcile(ctx, &event, s)
	})
	if err != nil || pending.ID == "" {
		return err
	}
	// Let the independently validated workspace hook take the lock first.
	yield(ctx)
	if ctx.Err() != nil {
		return errUnresolved
	}
	return inspect(func(s snapshot) error {
		if !creationTarget(s, event) || !sameTree(pending.Tree, s.spaces[pending.ID].Tree) {
			return errUnresolved
		}
		_, assigned := parseState(s.spaces[pending.ID].Tokens[stateKey])
		patches, warn := plan(s, &event)
		if !assigned || warn || len(patches) != 0 {
			return errUnresolved
		}
		return nil
	})
}

// Refresh handles the validated Plugin Action in one confirmed local session.
// The caller supplies the intended socket and expected parent PID.
func Refresh(ctx context.Context, socket string, peer int, env ...func(string) string) error {
	var load allocationLoader
	if len(env) != 0 {
		load = managedAllocation(env[0])
	}
	planner, allocationErr := reconcilePlanner(nil, load)
	err := manual(ctx, socket, peer, false, true, planner)
	return allocationFailure(err, allocationErr)
}

func manual(ctx context.Context, socket string, peer int, discover, notify bool, planner func(snapshot) ([]patch, bool)) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if discover {
		peer = os.Getpid() // Only CLI learns its peer; Actions/hooks keep their expected parent.
	}
	e, err := localEndpoint(socket, peer)
	if err != nil {
		return err
	}
	if discover {
		conn, err := e.connect(ctx, true)
		if err != nil {
			return err
		}
		conn.Close()
	}
	return e.withLockedSnapshot(ctx, notify, func(s snapshot) error {
		return e.applyPlan(ctx, nil, s, planner, false, false)
	})
}

func (e *endpoint) withLockedSnapshot(ctx context.Context, notify bool, apply func(snapshot) error) (result error) {
	held, err := lock(ctx, filepath.Dir(e.path), e.path)
	if err != nil {
		return err
	}
	e.guard = held.valid
	defer func() {
		eligible := notify && held.valid()
		closed := held.Close() == nil
		e.guard = nil
		if eligible && closed {
			e.notifyMismatch(ctx, result)
		}
	}()
	s, err := e.snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	return apply(s)
}

func (e *endpoint) reconcile(ctx context.Context, event *event, s snapshot) error {
	planner, allocationErr := reconcilePlanner(event, e.allocation)
	err := e.applyPlan(ctx, event, s, planner, false, false)
	return allocationFailure(err, allocationErr)
}

func reconcilePlanner(event *event, load allocationLoader) (func(snapshot) ([]patch, bool), *error) {
	var failure error
	return func(s snapshot) ([]patch, bool) {
		failure = nil
		return planWithChoice(s, event, badges.Change{Action: badges.Reconcile}, rand.IntN, func() (bool, error) {
			if load == nil {
				return false, nil
			}
			mode, err := load()
			failure = err
			return mode, err
		})
	}, &failure
}

func allocationFailure(err error, failure *error) error {
	if *failure != nil && errors.Is(err, errUnresolved) {
		// Preserve an incomplete-write diagnostic from an earlier attempt.
		if err != errUnresolved {
			return errors.Join(err, *failure)
		}
		return *failure
	}
	return err
}

func (e *endpoint) applyPlan(ctx context.Context, event *event, s snapshot, planner func(snapshot) ([]patch, bool), reset, checkFocus bool) error {
	writes, replans := 0, 0
	attempted := false
	finish := func(err error) error {
		if reset && attempted {
			return fmt.Errorf("Reset incomplete after a write was attempted; outcome may be partial or unknown: %w", err)
		}
		if writes > 0 {
			return fmt.Errorf("reconciliation incomplete after confirmed writes; outcome may be partial or unknown: %w", err)
		}
		if attempted {
			return fmt.Errorf("reconciliation incomplete after a write was attempted; outcome may be partial or unknown: %w", err)
		}
		return err
	}
	for {
		patches, warn := planner(s)
		if warn {
			return finish(errUnresolved)
		}
		restart := false
		transfer := len(patches) > 0 && patches[0].transfer
		for _, p := range patches {
			fresh, err := e.snapshot(ctx)
			if err != nil {
				return finish(fmt.Errorf("prepatch snapshot: %w", err))
			}
			if !equal(s, fresh) || checkFocus && s.focus != fresh.focus {
				return finish(errStale)
			}
			var reply struct{ Type string }
			attempted = true
			err = e.rpc(ctx, p.kind+".report_metadata", map[string]any{p.kind + "_id": p.id, "source": "herdr-workspace-badges", "tokens": p.changes}, &reply)
			if err == nil && reply.Type != "ok" {
				err = errWire
			}
			if err != nil {
				if errors.Is(err, errEndpoint) {
					return finish(errors.New("API disconnected or changed; patch outcome unknown"))
				}
				// Report a later mismatch, but don't notify after an invalid reply.
				e.malformed = errors.Is(err, errWire)
				observed, readErr := e.snapshot(ctx)
				if readErr != nil {
					return finish(fmt.Errorf("patch failed; readback unavailable: %w", readErr))
				}
				if event != nil && !transfer && err == rpcError(p.kind+"_not_found") && contains(s, p) && !contains(observed, p) {
					if replans >= 2 {
						return finish(errors.New("disappearance replan limit reached"))
					}
					s = observed
					replans++
					restart = true
					break
				}
				return finish(errors.New("patch failed; state reread, no rollback"))
			}
			writes++
			accept(&s, p)
		}
		if restart {
			continue
		}
		if len(patches) > 0 {
			got, err := e.snapshot(ctx)
			if err != nil {
				return finish(fmt.Errorf("readback: %w", err))
			}
			if !equal(s, got) {
				return finish(errors.New("patch readback differed from expected state"))
			}
		}
		return nil
	}
}

func contains(s snapshot, p patch) bool {
	if p.kind == "pane" {
		return s.panes[p.id].ID != ""
	}
	return s.spaces[p.id].ID != ""
}

func accept(s *snapshot, p patch) {
	apply := func(t tokens) tokens {
		t = maps.Clone(t)
		if t == nil {
			t = make(tokens)
		}
		for k, v := range p.changes {
			if v == nil {
				delete(t, k)
			} else {
				t[k] = *v
			}
		}
		return t
	}
	if p.kind == "pane" {
		item := s.panes[p.id]
		item.Tokens = apply(item.Tokens)
		s.panes[p.id] = item
	} else {
		item := s.spaces[p.id]
		item.Tokens = apply(item.Tokens)
		s.spaces[p.id] = item
	}
}
