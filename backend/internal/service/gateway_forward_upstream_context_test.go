package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Claude Forward streaming requests must stay tied to the downstream request
// (including while waiting for response headers and across retry attempts).
// Non-stream requests keep that behavior unless the entry point explicitly
// enabled background draining after client disconnect.
func TestDetachClaudeForwardUpstreamContextPolicy(t *testing.T) {
	t.Run("stream keeps downstream cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attemptCtx, release := detachClaudeForwardUpstreamContext(ctx, true)
		defer release()
		cancel()
		select {
		case <-attemptCtx.Done():
			require.ErrorIs(t, attemptCtx.Err(), context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("streaming attempt context was detached from the client")
		}
	})

	t.Run("non-stream without drain keeps downstream cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		attemptCtx, release := detachClaudeForwardUpstreamContext(ctx, false)
		defer release()
		cancel()
		require.ErrorIs(t, attemptCtx.Err(), context.Canceled)
	})

	t.Run("non-stream with drain detaches until the drain timeout", func(t *testing.T) {
		clientCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		drainCtx, drain := WithNonStreamDisconnectDrain(clientCtx, time.Minute)
		require.NotNil(t, drain)
		defer drain.Stop()
		attemptCtx, release := detachClaudeForwardUpstreamContext(drainCtx, false)
		defer release()
		cancel()
		require.NoError(t, attemptCtx.Err(), "enabled non-stream drain must survive client disconnect")
		require.Nil(t, attemptCtx.Done(), "attempt lifetime is bounded by the transport drain timer")
	})
}
