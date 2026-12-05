//go:build unit

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/stretchr/testify/require"
)

func TestSettingsAndAccountResponsesExcludeRetiredTicketFields(t *testing.T) {
	deps := newContractDeps(t)
	status, body := doRequest(t, deps.router, http.MethodGet, "/api/v1/admin/settings", "", nil)
	require.Equal(t, http.StatusOK, status)
	var payload struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &payload))
	for key := range payload.Data {
		require.False(t, strings.HasPrefix(key, "openai_codex_ticket_"), key)
	}
	require.Contains(t, payload.Data, "openai_codex_client_version")
	for _, account := range []any{dto.Account{}, dto.AccountListItem{}} {
		raw, err := json.Marshal(account)
		require.NoError(t, err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		require.NotContains(t, fields, "codex_turn_tickets")
		require.Contains(t, fields, "id")
	}
}
