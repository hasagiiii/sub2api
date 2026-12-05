package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRedactLegacyAccountExtra(t *testing.T) {
	source := map[string]any{
		"codex_turn_ticket:gpt-6-astra": "private",
		"codex_harvest_proxy_url":       "http://user:secret@proxy.test",
		"unrelated":                     true,
	}
	redacted := RedactLegacyAccountExtra(source)
	require.Equal(t, map[string]any{"unrelated": true}, redacted)
	require.Len(t, source, 3)
	require.Nil(t, RedactLegacyAccountExtra(nil))
}
