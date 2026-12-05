package routes

import (
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAccountRoutesExcludeRetiredHarvestEndpoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	registerAccountRoutes(router.Group("/api/v1/admin"), &handler.Handlers{Admin: &handler.AdminHandlers{}}, func(c *gin.Context) { c.Next() })
	registered := map[string]bool{}
	for _, route := range router.Routes() {
		registered[route.Method+" "+route.Path] = true
	}
	for _, endpoint := range []string{
		"GET /codex-harvest-flow", "GET /codex-harvest-controls", "PUT /codex-harvest-controls",
		"GET /codex-harvest-nodes", "POST /codex-harvest-nodes/reset",
		"PUT /:id/codex-skip-harvest", "POST /:id/manual-harvest", "POST /:id/state-probe",
	} {
		method, path, _ := strings.Cut(endpoint, " ")
		require.False(t, registered[method+" /api/v1/admin/accounts"+path], endpoint)
	}
	require.True(t, registered["GET /api/v1/admin/accounts"])
	require.True(t, registered["POST /api/v1/admin/accounts/:id/test"])
	require.True(t, registered["POST /api/v1/admin/accounts/:id/pelican-test"])
}
