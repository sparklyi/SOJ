package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"
)

func TestRunHTTPServerReturnsListenError(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := &http.Server{Addr: held.Addr().String()}
	defer func() { _ = server.Close() }()
	done := make(chan error, 1)
	go func() { done <- runHTTPServer(ctx, server, time.Second) }()

	select {
	case err := <-done:
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "listen" || !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("runHTTPServer() = %v, want address-in-use listen error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runHTTPServer did not return the bind failure")
	}
}

func TestRunHTTPServerDrainsInflightRequest(t *testing.T) {
	// Bound the test and the client independently of the server cancellation.
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listening := make(chan string, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	shuttingDown := make(chan struct{})
	server := &http.Server{
		Addr: "127.0.0.1:0",
		// Read the actual address after binding, without a probe or port reuse.
		BaseContext: func(l net.Listener) context.Context {
			listening <- l.Addr().String()
			return context.Background()
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(finished)
			close(started)
			select {
			case <-release:
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
				w.WriteHeader(http.StatusInternalServerError)
			case <-deadline.Done():
				w.WriteHeader(http.StatusGatewayTimeout)
			}
		}),
	}
	defer func() { _ = server.Close() }()
	server.RegisterOnShutdown(func() { close(shuttingDown) })

	done := make(chan error, 1)
	go func() {
		err := runHTTPServer(ctx, server, 3*time.Second)
		// Observe completion here, before the test can release the handler
		// and accidentally hide an early return.
		select {
		case <-finished:
		default:
			if err == nil {
				err = errors.New("runHTTPServer returned before the handler finished")
			}
		}
		done <- err
	}()

	var addr string
	select {
	case addr = <-listening:
	case err := <-done:
		t.Fatalf("server exited before listening: %v", err)
	case <-deadline.Done():
		t.Fatal("server did not start")
	}
	req, err := http.NewRequestWithContext(deadline, http.MethodGet, "http://"+addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan error, 1)
	go func() {
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("GET returned %s, want 204", resp.Status)
			}
		}
		response <- err
	}()

	select {
	case <-started:
	case err := <-response:
		t.Fatalf("request ended before the handler started: %v", err)
	case <-deadline.Done():
		t.Fatal("handler did not start")
	}
	cancel()
	select {
	case <-shuttingDown:
	case err := <-done:
		t.Fatalf("server stopped with an active request: %v", err)
	case <-deadline.Done():
		t.Fatal("shutdown did not start")
	}
	close(release)

	select {
	case err := <-response:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline.Done():
		t.Fatal("request did not finish")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runHTTPServer() = %v, want nil", err)
		}
	case <-deadline.Done():
		t.Fatal("server did not finish shutting down")
	}
}

func TestRunHTTPServerReturnsShutdownDeadlineExceeded(t *testing.T) {
	watchdog, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	listening := make(chan string, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	server := &http.Server{
		Addr: "127.0.0.1:0",
		BaseContext: func(l net.Listener) context.Context {
			listening <- l.Addr().String()
			return context.Background()
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusNoContent)
		}),
	}
	// Keep the handler active until after the assertion, including on failure.
	defer func() {
		close(release)
		_ = server.Close()
	}()

	done := make(chan error, 1)
	go func() {
		done <- runHTTPServer(ctx, server, 50*time.Millisecond)
	}()

	var addr string
	select {
	case addr = <-listening:
	case err := <-done:
		t.Fatalf("server exited before listening: %v", err)
	case <-watchdog.Done():
		t.Fatal("server did not start")
	}
	req, err := http.NewRequestWithContext(watchdog, http.MethodGet, "http://"+addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan error, 1)
	go func() {
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := client.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		response <- err
	}()

	select {
	case <-started:
	case err := <-response:
		t.Fatalf("request ended before the handler started: %v", err)
	case err := <-done:
		t.Fatalf("server exited before the handler started: %v", err)
	case <-watchdog.Done():
		t.Fatal("handler did not start")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("runHTTPServer() = %v, want context.DeadlineExceeded", err)
		}
	case <-watchdog.Done():
		t.Fatal("runHTTPServer did not return by the outer deadline")
	}
}
