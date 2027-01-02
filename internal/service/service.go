// Package service owns the lifecycle of API and worker processes.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rmorlok/chatz/internal/auth"
	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/coordinator"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/preview"
	"github.com/rmorlok/chatz/internal/preview/redispreview"
	"github.com/rmorlok/chatz/internal/relay"
)

type endpoint struct {
	name   string
	server *http.Server
}

type workerTasks struct {
	startPoller  func() error
	stopPoller   func()
	pollerFailed <-chan struct{}
	runRelay     func(context.Context)
}

func newEndpoint(name string, addr config.Value, handler http.Handler) endpoint {
	return endpoint{name, &http.Server{
		Addr:              string(addr),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
		// net/http diagnostics may contain raw request lines.
		ErrorLog: log.New(io.Discard, "", 0),
	}}
}

// Run starts the configured roles and keeps their clients open until the
// listeners and worker tasks stop. Startup errors unwind partial setup.
func Run(ctx context.Context, cfg config.Settings, logger *slog.Logger, now func() time.Time) error {
	var accounts *database.Accounts
	var conversations *database.Conversations
	if cfg.Database != nil {
		pool, err := database.Open(ctx, *cfg.Database)
		if err != nil {
			return err
		}
		defer pool.Close()
		accounts = database.NewAccounts(pool, now)
		conversations = database.NewConversations(pool, now)
	}

	var ready atomic.Bool
	var endpoints []endpoint
	if cfg.API != nil {
		browser, err := auth.New(ctx, cfg, accounts, now)
		if err != nil {
			return err
		}
		clients, err := openClients(ctx, config.API, cfg, logger)
		if err != nil {
			return err
		}
		defer clients.close()
		var live liveReader
		if clients.redis != nil {
			live = redispreview.New(clients.redis)
		}
		// Shutdown normally waits for requests to finish. Tell subscriptions
		// to detach while allowing ordinary requests to drain as usual.
		streams, stop := context.WithCancel(ctx)
		defer stop()
		r := apiRouter(streams, logger, now, browser, conversations, live)
		api := newEndpoint("api", cfg.API.Address, r)
		api.server.RegisterOnShutdown(stop)
		endpoints = append(endpoints, api, newEndpoint("api-health", cfg.API.HealthAddress, probes(&ready, clients)))
	}
	var tasks *workerTasks
	if cfg.Worker != nil {
		clients, err := openClients(ctx, config.Worker, cfg, logger)
		if err != nil {
			return err
		}
		defer clients.close()
		endpoints = append(endpoints, newEndpoint("worker-health", cfg.Worker.HealthAddress, probes(&ready, clients)))
		if conversations != nil && clients.temporal != nil {
			// Leave the publisher nil only when Redis is unconfigured. Even
			// after a failed startup ping the pool can recover during a turn.
			var publisher preview.Publisher
			if clients.redis != nil {
				publisher = redispreview.New(clients.redis)
			}
			poller, failed := coordinator.NewWorker(clients.temporal, conversations, publisher)
			tasks = &workerTasks{
				startPoller:  poller.Start,
				stopPoller:   poller.Stop,
				pollerFailed: failed,
				runRelay:     relay.New(conversations, clients.temporal, logger).Run,
			}
		}
	}
	return serve(ctx, logger, endpoints, &ready, net.Listen, tasks)
}

// Bind everything before admitting requests. A bind or serving failure in
// either role tears down the entire process, just like SIGTERM.
func serve(ctx context.Context, logger *slog.Logger, endpoints []endpoint, ready *atomic.Bool,
	listen func(string, string) (net.Listener, error), tasks *workerTasks) error {
	var listeners []net.Listener
	closeListeners := func() {
		for _, ln := range listeners {
			_ = ln.Close()
		}
	}
	for _, ep := range endpoints {
		ln, err := listen("tcp", ep.server.Addr)
		if err != nil {
			closeListeners()
			return fmt.Errorf("cannot bind %s listener, check its configured address and port", ep.name)
		}
		listeners = append(listeners, ln)
	}
	if tasks != nil && tasks.startPoller() != nil {
		closeListeners()
		return errors.New("cannot start Temporal worker")
	}

	var wg sync.WaitGroup
	relayCtx, stopRelay := context.WithCancel(ctx)
	var pollerFailed <-chan struct{}
	if tasks != nil {
		pollerFailed = tasks.pollerFailed
		wg.Go(func() { tasks.runRelay(relayCtx) })
	}
	exits := make(chan error, len(endpoints))
	for i, ep := range endpoints {
		go func() {
			err := ep.server.Serve(listeners[i])
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				exits <- fmt.Errorf("%s listener failed", ep.name)
				return
			}
			exits <- nil
		}()
		logger.Info("listening", "component", ep.name)
	}
	ready.Store(true)

	var failure error
	select {
	case <-ctx.Done():
	case <-pollerFailed:
		failure = errors.New("Temporal worker stopped after a fatal polling error")
	case failure = <-exits:
	}
	ready.Store(false)
	stopRelay()
	drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if tasks != nil {
		wg.Go(tasks.stopPoller)
	}
	for _, ep := range endpoints {
		wg.Go(func() {
			if ep.server.Shutdown(drain) != nil {
				_ = ep.server.Close()
			}
		})
	}
	wg.Wait()
	if failure != nil {
		return failure
	}
	if err := drain.Err(); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	logger.Info("shutdown complete")
	return nil
}
