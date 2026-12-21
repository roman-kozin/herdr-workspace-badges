package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

type protocolMismatch struct{ actual int }

func (m protocolMismatch) Error() string {
	return fmt.Sprintf("unsupported Herdr API protocol: expected %d, got %d; update the plugin", snapshotProtocol, m.actual)
}

// A silent notification is the only RPC allowed after a proven mismatch.
// This is best effort; the original failure is always returned to the caller.
func (e *endpoint) notifyMismatch(ctx context.Context, err error) {
	var mismatch protocolMismatch
	if ctx.Err() != nil || e.guard != nil || e.malformed || !errors.As(err, &mismatch) {
		return
	}
	// A result (including shown=false) or a refusal changes nothing.
	var reply json.RawMessage
	_ = e.rpc(ctx, "notification.show", map[string]string{
		"title": "Herdr Workspace Badges", "body": mismatch.Error(), "sound": "none",
	}, &reply)
}
