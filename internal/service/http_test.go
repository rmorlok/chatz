package service

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestRequestLogs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var out bytes.Buffer
	logger := NewLogger(&out)
	clock := time.Unix(0, 0)
	r := router(logger, func() time.Time { clock = clock.Add(2 * time.Millisecond); return clock }, http.NotFoundHandler())
	r.POST("/auth/:operation", func(c *gin.Context) {
		require.NotEmpty(t, c.GetString(requestID))
		c.Redirect(http.StatusSeeOther, "https://example.com/?authToken=secret-location")
	})
	r.GET("/panic", func(c *gin.Context) { panic("secret-panic") })
	var last string
	for _, tc := range []struct {
		method, path, route string
		status              int
	}{
		{"POST", "/auth/secret-param?code=secret-code&state=secret-state", "/auth/:operation", 303},
		{"GET", "/panic", "/panic", 500},
		{"GET", "/secret-unknown?authToken=secret-token", "", 404},
		{"GET", "/readyz", "", 404},
	} {
		out.Reset()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("secret-body"))
		req.Header.Set("Cookie", "id=secret-cookie")
		req.Header.Set(requestID, "secret-client-id")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code)
		id := w.Header().Get(requestID)
		require.NotEmpty(t, id)
		require.NotEqual(t, last, id)
		last = id
		require.NotContains(t, out.String(), "secret-")
		var event map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &event))
		require.Equal(t, id, event["request_id"])
		require.Equal(t, tc.route, event["route"])
		require.EqualValues(t, tc.status, event["status"])
		require.EqualValues(t, 2, event["elapsed_ms"])
	}
	logger.With("token", "secret-key").Info("operation", "cookie", "secret-session", "body", "secret-request", slog.Group("headers", "Location", "secret-redirect"))
	require.NotContains(t, out.String(), "secret-")
}

func TestProbeReadiness(t *testing.T) {
	var ready atomic.Bool
	h := probes(&ready, &roleClients{})
	status := func(path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	require.Equal(t, 200, status("/livez"))
	require.Equal(t, 503, status("/readyz"))
	ready.Store(true)
	require.Equal(t, 200, status("/readyz"))
	require.Equal(t, 404, status("/"))
}
