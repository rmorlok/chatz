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
	"go.opentelemetry.io/otel/attribute"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	temporallog "go.temporal.io/sdk/log"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
	"github.com/rmorlok/chatz/internal/storage"
)

// defaultMaxLiveViewers budgets one blocking Redis connection per viewer
// per API process. Connections open on demand, independently of CPU count.
const defaultMaxLiveViewers = 64

// roleClients owns one role's pools, even in a combined process.
type roleClients struct {
	redis         *redis.Client // Short commands, including snapshots and health checks.
	subscriptions *redis.Client // API only. A quiet viewer can occupy a socket for an entire XREAD.
	live          *liveDelivery
	objects       *storage.Store
	temporal      client.Client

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
	if cfg.Redis != nil {
		var err error
		c.redis, err = openRedis(cfg, "chatz-"+string(role), 0)
		if err != nil {
			c.close()
			return nil, err
		}
		if role == config.API {
			limit := defaultMaxLiveViewers
			if cfg.API != nil && cfg.API.MaxLiveViewers > 0 {
				limit = cfg.API.MaxLiveViewers
			}
			c.subscriptions, err = openRedis(cfg, "chatz-api-streams", limit)
			if err != nil {
				c.close()
				return nil, err
			}
			c.live = &liveDelivery{
				snapshots: redispreview.New(c.redis),
				events:    redispreview.New(c.subscriptions),
				slots:     make(chan struct{}, limit),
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

// openRedis creates an independent pool. Zero keeps the normal go-redis
// defaults. For subscriptions, cap both the pool and its overflow at the
// number of admitted readers. Each reader issues one command at a time.
func openRedis(cfg config.Settings, name string, limit int) (*redis.Client, error) {
	// A preview's deadline covers pool acquisition and socket I/O. Use
	// one dial attempt and disable command retries because an append
	// can succeed even when its acknowledgement is lost.
	r := redis.NewClient(&redis.Options{
		Addr: string(cfg.Redis.Address), Password: string(cfg.Redis.Password), ClientName: name,
		ContextTimeoutEnabled: true, DialTimeout: time.Second, DialerRetries: 1, MaxRetries: -1,
		PoolSize: limit, MaxActiveConns: limit,
	})
	if cfg.Telemetry != nil && cfg.Telemetry.Exporter.Endpoint != "" {
		// Distinguish pools at the same address without recording arguments
		// that can include draft and message text.
		pool := redisotel.WithAttributes(attribute.String("redis.client", name))
		if redisotel.InstrumentTracing(r, pool, redisotel.WithDBStatement(false)) != nil ||
			redisotel.InstrumentMetrics(r, pool) != nil {
			_ = r.Close()
			return nil, errors.New("cannot instrument Redis client")
		}
	}
	return r, nil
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

// close stops the health monitor before releasing all initialized pools.
// It also handles partially constructed roles after a startup failure.
func (c *roleClients) close() {
	if c.cancel != nil {
		c.cancel()
		c.monitor.Wait()
	}
	if c.temporal != nil {
		c.temporal.Close()
	}
	if c.subscriptions != nil {
		_ = c.subscriptions.Close()
	}
	if c.redis != nil {
		_ = c.redis.Close()
	}
	if c.objects != nil {
		c.objects.Close()
	}
}
