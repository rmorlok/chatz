package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testListeners []net.Listener

func (listeners *testListeners) listen(network, addr string) (net.Listener, error) {
	ln, err := net.Listen(network, addr)
	if err == nil {
		*listeners = append(*listeners, ln)
	}
	return ln, err
}

func TestBindFailureClosesOtherListeners(t *testing.T) {
	var listeners testListeners
	listen := func(network, addr string) (net.Listener, error) {
		if len(listeners) > 0 {
			return nil, errors.New("sensitive bind error")
		}
		return listeners.listen(network, addr)
	}
	var ready atomic.Bool
	endpoints := []endpoint{
		newEndpoint("api", "127.0.0.1:0", http.NotFoundHandler()),
		newEndpoint("worker-health", "127.0.0.1:0", probes(&ready, &roleClients{})),
	}
	err := serve(t.Context(), NewLogger(io.Discard), endpoints, &ready, listen, &workerTasks{startPoller: func() error {
		t.Error("worker started before listeners were bound")
		return errors.New("unexpected start")
	}})
	require.ErrorContains(t, err, "worker-health")
	require.NotContains(t, err.Error(), "sensitive")
	require.False(t, ready.Load())
	require.ErrorIs(t, listeners[0].Close(), net.ErrClosed)
}

func TestWorkerStartFailureClosesListeners(t *testing.T) {
	var ready atomic.Bool
	var listeners testListeners
	endpoints := []endpoint{
		newEndpoint("api", "127.0.0.1:0", http.NotFoundHandler()),
		newEndpoint("worker-health", "127.0.0.1:0", probes(&ready, &roleClients{})),
	}
	tasks := &workerTasks{
		startPoller: func() error {
			require.Len(t, listeners, len(endpoints))
			require.False(t, ready.Load())
			return errors.New("sensitive Temporal error")
		},
		runRelay: func(context.Context) { t.Error("relay started without poller") },
	}
	err := serve(t.Context(), NewLogger(io.Discard), endpoints, &ready, listeners.listen, tasks)
	require.ErrorContains(t, err, "Temporal worker")
	require.NotContains(t, err.Error(), "sensitive")
	require.False(t, ready.Load())
	for _, ln := range listeners {
		require.ErrorIs(t, ln.Close(), net.ErrClosed)
	}
}

func TestCoordinatedDrain(t *testing.T) {
	t.Run("shutdown", func(t *testing.T) { testCoordinatedDrain(t, false) })
	t.Run("fatal polling error", func(t *testing.T) { testCoordinatedDrain(t, true) })
}

func testCoordinatedDrain(t *testing.T, fatalPoll bool) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	release := make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	var ready atomic.Bool
	endpoints := []endpoint{
		newEndpoint("api", "127.0.0.1:0", slow),
		newEndpoint("api-health", "127.0.0.1:0", probes(&ready, &roleClients{})),
		newEndpoint("worker-health", "127.0.0.1:0", probes(&ready, &roleClients{})),
	}
	var listeners testListeners
	done := make(chan error, 1)
	pollerFailed := make(chan struct{})
	var polling, relayStopped atomic.Bool
	tasks := &workerTasks{
		startPoller: func() error {
			polling.Store(true)
			return nil
		},
		stopPoller:   func() { polling.Store(false) },
		pollerFailed: pollerFailed,
		runRelay: func(ctx context.Context) {
			<-ctx.Done()
			relayStopped.Store(true)
		},
	}
	go func() { done <- serve(ctx, NewLogger(io.Discard), endpoints, &ready, listeners.listen, tasks) }()
	require.Eventually(t, ready.Load, 3*time.Second, time.Millisecond)
	require.True(t, polling.Load())
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	for _, ln := range listeners[1:] {
		res, err := client.Get("http://" + ln.Addr().String() + "/readyz")
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
	}
	response := make(chan int, 1)
	go func() {
		res, err := client.Get("http://" + listeners[0].Addr().String())
		if err != nil {
			response <- 0
			return
		}
		res.Body.Close()
		response <- res.StatusCode
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach handler")
	}
	if fatalPoll {
		close(pollerFailed)
	} else {
		cancel()
	}
	require.Eventually(t, func() bool { return !ready.Load() }, time.Second, time.Millisecond)
	select {
	case <-done:
		t.Fatal("shutdown did not wait for the pending request")
	default:
	}
	close(release)
	require.Equal(t, http.StatusNoContent, <-response)
	select {
	case err := <-done:
		if fatalPoll {
			require.ErrorContains(t, err, "fatal polling error")
			require.NoError(t, ctx.Err(), "polling failure must initiate shutdown independently")
		} else {
			require.NoError(t, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown stalled")
	}
	require.True(t, relayStopped.Load())
	require.False(t, polling.Load())
	for _, ln := range listeners {
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if conn != nil {
			_ = conn.Close()
		}
		require.Error(t, err)
	}
}
