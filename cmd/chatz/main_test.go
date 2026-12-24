package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestServeCommands(t *testing.T) {
	gin.SetMode(gin.TestMode)
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(`
api: {address: "127.0.0.1:0", healthAddress: "127.0.0.1:0"}
worker: {healthAddress: "127.0.0.1:0"}
`), 0600))
	for _, role := range []string{"api", "worker", "all"} {
		t.Run(role, func(t *testing.T) {
			root := command()
			var buf bytes.Buffer
			root.SetErr(&buf)
			root.SetArgs([]string{"serve", role, "--config", configPath})
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.NoError(t, root.ExecuteContext(ctx))
			require.Contains(t, buf.String(), "shutdown complete")
			if role != "api" {
				require.Contains(t, buf.String(), "worker-health")
			} else {
				require.NotContains(t, buf.String(), "worker-health")
			}
			if role != "worker" {
				require.Contains(t, buf.String(), "api-health")
			} else {
				require.NotContains(t, buf.String(), "api-health")
			}
		})
	}
}

func TestSchemaMatchesCheckedInFile(t *testing.T) {
	var stdout bytes.Buffer
	cmd := command()
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"schema"})
	require.NoError(t, cmd.Execute())
	expected, err := os.ReadFile("../../config/schema.json")
	require.NoError(t, err)
	require.Equal(t, string(expected), stdout.String(), "run go run ./cmd/chatz schema > config/schema.json")
}
