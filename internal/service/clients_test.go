package service

import (
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
)

func TestRedisDegradesAndRecovers(t *testing.T) {
	server := miniredis.RunT(t)
	server.RequireAuth("unavailable")
	cfg := config.Settings{Redis: &config.Redis{Address: config.Value(server.Addr()), Password: "secret"}}
	cfg.Telemetry = &config.Telemetry{}
	cfg.Telemetry.Exporter.Endpoint = "http://localhost:4317"
	var log bytes.Buffer
	logger := NewLogger(&log)
	c, err := openClients(t.Context(), config.API, cfg, logger)
	require.NoError(t, err)
	var ready atomic.Bool
	ready.Store(true)
	handler := probes(&ready, c)
	check := func(want string) {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/readyz", nil))
		require.Equal(t, 200, w.Code)
		require.JSONEq(t, want, w.Body.String())
	}
	check(`{"status":"degraded","redis":"unavailable"}`)
	server.RequireAuth("secret")
	c.probeRedis(t.Context(), logger)
	check(`{"status":"ready","redis":"connected"}`)
	server.Close()
	c.probeRedis(t.Context(), logger)
	check(`{"status":"degraded","redis":"unavailable"}`)
	require.NoError(t, server.Restart())
	c.probeRedis(t.Context(), logger)
	check(`{"status":"ready","redis":"connected"}`)
	c.close()
	require.Error(t, c.redis.Ping(t.Context()).Err())
	require.Contains(t, log.String(), "Redis recovered")
	require.NotContains(t, log.String(), "secret")
}

// TestSubscriptionPool checks the default budget and the lifetime of
// the API-only Redis client independently of the main pool.
func TestSubscriptionPool(t *testing.T) {
	server := miniredis.RunT(t)
	cfg := config.Settings{Redis: &config.Redis{Address: config.Value(server.Addr())}}
	logger := NewLogger(io.Discard)

	// The API pings only the short-command pool until a viewer arrives.
	api, err := openClients(t.Context(), config.API, cfg, logger)
	require.NoError(t, err)
	t.Cleanup(api.close)
	require.Equal(t, defaultMaxLiveViewers, cap(api.live.slots))
	require.Equal(t, cap(api.live.slots), api.subscriptions.Options().MaxActiveConns)
	require.Equal(t, 1, server.CurrentConnectionCount())

	// Exercise the second pool and check shutdown releases both clients.
	require.NoError(t, api.subscriptions.Ping(t.Context()).Err())
	require.Equal(t, 2, server.CurrentConnectionCount())
	api.close()
	require.Error(t, api.subscriptions.Ping(t.Context()).Err())
	require.Error(t, api.redis.Ping(t.Context()).Err())

	// A worker publishes previews but never holds a subscription.
	worker, err := openClients(t.Context(), config.Worker, cfg, logger)
	require.NoError(t, err)
	t.Cleanup(worker.close)
	require.Nil(t, worker.subscriptions)
	require.Nil(t, worker.live)
}

func TestRedisPoolLifecycle(t *testing.T) {
	for _, role := range []config.Role{config.API, config.Worker, config.All} {
		t.Run(string(role), func(t *testing.T) {
			server := miniredis.RunT(t)
			cfg := config.Settings{Redis: &config.Redis{Address: config.Value(server.Addr())}}
			count := 0
			if role != config.Worker {
				cfg.API = &config.APISettings{Address: "127.0.0.1:0", HealthAddress: "127.0.0.1:0"}
				count++
			}
			if role != config.API {
				cfg.Worker = &config.WorkerSettings{HealthAddress: "127.0.0.1:0"}
				count++
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg, NewLogger(io.Discard), time.Now) }()
			require.Eventually(t, func() bool { return server.CurrentConnectionCount() == count }, time.Second, time.Millisecond)
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown did not close clients")
			}
			require.Eventually(t, func() bool { return server.CurrentConnectionCount() == 0 }, time.Second, time.Millisecond)
		})
	}
}

func TestAPIStartsWithoutTemporal(t *testing.T) {
	// Even if passed the combined config, API construction never dials Temporal.
	cfg := config.Settings{Temporal: &config.Temporal{Address: "127.0.0.1:0", Namespace: "private"}}
	logger := NewLogger(io.Discard)
	api, err := openClients(t.Context(), config.API, cfg, logger)
	require.NoError(t, err)
	defer api.close()
	require.Nil(t, api.temporal)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = openClients(ctx, config.Worker, cfg, logger)
	require.ErrorContains(t, err, "Temporal")
}

func TestCombinedStartupFailureClosesBothPools(t *testing.T) {
	server := miniredis.RunT(t)
	cfg := config.Settings{
		API:      &config.APISettings{},
		Worker:   &config.WorkerSettings{},
		Redis:    &config.Redis{Address: config.Value(server.Addr())},
		Temporal: &config.Temporal{Address: "127.0.0.1:0", Namespace: "private"},
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := Run(ctx, cfg, NewLogger(io.Discard), time.Now)
	require.ErrorContains(t, err, "Temporal")
	require.GreaterOrEqual(t, server.TotalConnectionCount(), 2)
	require.Eventually(t, func() bool { return server.CurrentConnectionCount() == 0 }, time.Second, time.Millisecond)
}
