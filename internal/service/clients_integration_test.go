package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/storage"
)

// TestComposeClients uses the real Redis, Temporal and SeaweedFS from bootstrap.
// It disconnects only this test's own Redis connection and uses fresh object keys.
func TestComposeClients(t *testing.T) {
	if os.Getenv("CHATZ_TEST_CLIENTS") != "1" {
		t.Skip("see docs/clients.md to run against the local Compose stack")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg, err := config.Load("../../config/local-services.yaml", config.All)
	require.NoError(t, err)
	logger := NewLogger(io.Discard)
	api, err := openClients(ctx, config.API, cfg, logger)
	require.NoError(t, err)
	defer api.close()
	require.Nil(t, api.temporal)
	worker, err := openClients(ctx, config.Worker, cfg, logger)
	require.NoError(t, err)
	defer worker.close()
	require.NotNil(t, worker.temporal)
	require.False(t, api.degraded.Load())
	require.False(t, worker.degraded.Load())

	// Closing a single server-side socket forces the client to reconnect.
	id, err := api.redis.ClientID(ctx).Result()
	require.NoError(t, err)
	killed, err := worker.redis.Do(ctx, "CLIENT", "KILL", "ID", id).Int()
	require.NoError(t, err)
	require.Equal(t, 1, killed)
	require.Eventually(t, func() bool {
		fresh, err := api.redis.ClientID(ctx).Result()
		return err == nil && fresh != id
	}, 3*time.Second, 50*time.Millisecond)

	const conversation = "cnv_7Ks9mPqR2xvN3bXY"
	const other = "cnv_xXxXxXxXxXxXxXxX"
	token, err := worker.objects.Put(ctx, conversation, strings.NewReader("test content"))
	require.NoError(t, err)
	defer worker.objects.Delete(ctx, conversation, token)
	url := string(cfg.Storage.Endpoint) + "/chatz/chatz/" + conversation + "/" + token
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusForbidden, res.StatusCode)

	require.NoError(t, worker.objects.Delete(ctx, other, token))
	reader, err := api.objects.Open(ctx, conversation, token)
	require.NoError(t, err)
	data, err := io.ReadAll(reader)
	reader.Close()
	require.NoError(t, err)
	require.Equal(t, "test content", string(data))
	require.NoError(t, worker.objects.Delete(ctx, conversation, token))
	_, err = api.objects.Open(ctx, conversation, token)
	require.ErrorIs(t, err, storage.ErrNotFound)

	cfg.Temporal.Namespace = "missing-namespace-for-test"
	_, err = connectTemporal(ctx, *cfg.Temporal, logger)
	require.ErrorContains(t, err, "namespace")
}
