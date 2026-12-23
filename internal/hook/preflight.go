package hook

import (
	"context"
	"os"
	"time"
)

// SetupSession binds manual Setup to the initially verified peer and socket.
// Subsequent snapshots and Refresh must not rediscover a replacement session.
type SetupSession struct{ endpoint *endpoint }

func (s *SetupSession) Preflight(socket string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if s.endpoint == nil {
		e, err := localEndpoint(socket, os.Getpid())
		if err != nil {
			return err
		}
		conn, err := e.connect(ctx, true)
		if err != nil {
			return err
		}
		conn.Close()
		s.endpoint = &e
	}
	if socket != s.endpoint.path {
		return errEndpoint
	}
	_, err := s.endpoint.snapshot(ctx)
	return err
}

func (s *SetupSession) Refresh(socket string) error {
	if s.endpoint == nil || socket != s.endpoint.path {
		return errEndpoint
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if err := s.endpoint.check(); err != nil {
		return err
	}
	return s.endpoint.withLockedSnapshot(ctx, false, func(snap snapshot) error {
		return s.endpoint.reconcile(ctx, nil, snap)
	})
}
