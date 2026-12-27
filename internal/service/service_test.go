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

func TestBindFailureClosesOtherListeners(t *testing.T) {
	var first net.Listener
	listen := func(_, addr string) (net.Listener, error) {
		if first != nil {
			return nil, errors.New("sensitive bind error")
		}
		var err error
		first, err = net.Listen("tcp", addr)
		return first, err
	}
	var ready atomic.Bool
	endpoints := []endpoint{
		newEndpoint("api", "127.0.0.1:0", http.NotFoundHandler()),
		newEndpoint("worker-health", "127.0.0.1:0", probes(&ready, &roleClients{})),
	}
	err := serve(t.Context(), NewLogger(io.Discard), endpoints, &ready, listen, func(context.Context) {
		t.Error("worker started before listeners were bound")
	})
	require.ErrorContains(t, err, "worker-health")
	require.NotContains(t, err.Error(), "sensitive")
	require.False(t, ready.Load())
	require.ErrorIs(t, first.Close(), net.ErrClosed)
}

func TestCoordinatedDrain(t *testing.T) {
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
	var listeners []net.Listener
	listen := func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		if err == nil {
			listeners = append(listeners, ln)
		}
		return ln, err
	}
	done := make(chan error, 1)
	workerStopped := make(chan struct{})
	runWorker := func(ctx context.Context) {
		<-ctx.Done()
		close(workerStopped)
	}
	go func() { done <- serve(ctx, NewLogger(io.Discard), endpoints, &ready, listen, runWorker) }()
	require.Eventually(t, ready.Load, 3*time.Second, time.Millisecond)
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
	cancel()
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
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown stalled")
	}
	select {
	case <-workerStopped:
	default:
		t.Fatal("worker still running after shutdown")
	}
	for _, ln := range listeners {
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if conn != nil {
			_ = conn.Close()
		}
		require.Error(t, err)
	}
}
