package service

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/storage"
)

// Each role owns its pools, even in a combined process.
type roleClients struct {
	redis    *redis.Client
	objects  *storage.Store
	temporal client.Client

	degraded atomic.Bool
	cancel   context.CancelFunc
	monitor  sync.WaitGroup
}

// openClients allocates the configured clients for one role. Redis
// connectivity is optional and monitored throughout the role's lifetime.
func openClients(ctx context.Context, role config.Role, cfg config.Settings, logger *slog.Logger) (*roleClients, error) {
	c := &roleClients{}
	if s := cfg.Storage; s != nil {
		store, err := storage.New(ctx, *s)
		if err != nil {
			return nil, err
		}
		c.objects = store
	}
	if r := cfg.Redis; r != nil {
		// A preview's deadline covers pool acquisition and socket I/O. Use
		// one dial attempt and disable command retries because an append
		// can succeed even when its acknowledgement is lost.
		c.redis = redis.NewClient(&redis.Options{
			Addr: string(r.Address), Password: string(r.Password), ClientName: "chatz-" + string(role),
			ContextTimeoutEnabled: true, DialTimeout: time.Second, DialerRetries: 1, MaxRetries: -1,
		})
		if cfg.Telemetry != nil && cfg.Telemetry.Exporter.Endpoint != "" {
			// Command arguments can include draft and message text.
			if redisotel.InstrumentTracing(c.redis, redisotel.WithDBStatement(false)) != nil ||
				redisotel.InstrumentMetrics(c.redis) != nil {
				c.close()
				return nil, errors.New("cannot instrument Redis client")
			}
		}
		c.monitorRedis(ctx, logger.With("component", role))
	}
	if role == config.Worker && cfg.Temporal != nil {
		worker, err := connectTemporal(ctx, *cfg.Temporal, logger)
		if err != nil {
			c.close()
			return nil, err
		}
		c.temporal = worker
	}
	return c, nil
}

func connectTemporal(ctx context.Context, cfg config.Temporal, logger *slog.Logger) (client.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	worker, err := client.DialContext(ctx, client.Options{
		HostPort: string(cfg.Address), Namespace: string(cfg.Namespace),
		Logger: temporallog.NewStructuredLogger(logger),
	})
	if err != nil {
		return nil, errors.New("cannot connect to Temporal")
	}
	// A successful frontend dial does not guarantee that provisioning finished.
	_, err = worker.WorkflowService().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{
		Namespace: string(cfg.Namespace),
	})
	if err != nil {
		worker.Close()
		return nil, errors.New("cannot verify Temporal namespace")
	}
	return worker, nil
}

func (c *roleClients) probeRedis(ctx context.Context, logger *slog.Logger) {
	ping, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	failed := c.redis.Ping(ping).Err() != nil
	if ctx.Err() != nil || c.degraded.Swap(failed) == failed {
		return
	}
	if failed {
		logger.Warn("Redis unavailable, running in degraded mode")
	} else {
		logger.Info("Redis recovered")
	}
}

func (c *roleClients) monitorRedis(ctx context.Context, logger *slog.Logger) {
	ctx, c.cancel = context.WithCancel(ctx)
	c.probeRedis(ctx, logger)
	c.monitor.Go(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.probeRedis(ctx, logger)
			}
		}
	})
}

func (c *roleClients) close() {
	if c.cancel != nil {
		c.cancel()
		c.monitor.Wait()
	}
	if c.temporal != nil {
		c.temporal.Close()
	}
	if c.redis != nil {
		_ = c.redis.Close()
	}
	if c.objects != nil {
		c.objects.Close()
	}
}
