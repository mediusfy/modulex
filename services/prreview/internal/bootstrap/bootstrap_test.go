package bootstrap

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

// TestServe_DrainsInFlightRequestOnShutdown is the SIGTERM case: the
// context is cancelled while a request is still running, and that request
// must complete with its real response before serve returns cleanly.
func TestServe_DrainsInFlightRequestOnShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		if r.Context().Err() != nil {
			t.Error("request context was cancelled by the shutdown signal")
		}
		_, _ = io.WriteString(w, "done")
	})

	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- serve(ctx, ln, newServer(mux), slog.New(slog.DiscardHandler), 5*time.Second) }()

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ln.Addr().String()+"/slow", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		got <- result{body: string(b), err: err}
	}()

	<-started
	cancel() // the shutdown signal arrives mid-request
	select {
	case err := <-served:
		t.Fatalf("serve returned %v before the in-flight request finished", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)

	r := <-got
	if r.err != nil || r.body != "done" {
		t.Fatalf("in-flight request: body %q, err %v; want \"done\", nil", r.body, r.err)
	}
	if err := <-served; err != nil {
		t.Fatalf("serve after clean shutdown: %v, want nil", err)
	}
}

// TestServe_ShutdownTimeout reports a request that outlives the shutdown
// window instead of hanging forever.
func TestServe_ShutdownTimeout(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	mux := http.NewServeMux()
	mux.HandleFunc("/stuck", func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	})

	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, ln, newServer(mux), slog.New(slog.DiscardHandler), 50*time.Millisecond) }()
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+ln.Addr().String()+"/stuck", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()

	<-started
	cancel()
	if err := <-served; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("serve error %v, want one wrapping context.DeadlineExceeded", err)
	}
}

func TestServe_ListenerFailureIsReturned(t *testing.T) {
	ln := listen(t)
	_ = ln.Close() // Serve on a closed listener fails at once
	err := serve(context.Background(), ln, newServer(http.NewServeMux()), slog.New(slog.DiscardHandler), time.Second)
	if err == nil {
		t.Fatal("serve on a closed listener returned nil")
	}
}

func TestRequireEnv(t *testing.T) {
	t.Setenv("PRREVIEW_TEST_SET", "v")
	t.Setenv("PRREVIEW_TEST_EMPTY", "")
	if v, err := RequireEnv("PRREVIEW_TEST_SET"); err != nil || v != "v" {
		t.Fatalf("RequireEnv(set) = %q, %v", v, err)
	}
	if _, err := RequireEnv("PRREVIEW_TEST_EMPTY"); !errors.Is(err, ErrMissingEnv) {
		t.Fatalf("RequireEnv(empty) error %v, want ErrMissingEnv", err)
	}
}

func TestOpenStore_UnknownBackend(t *testing.T) {
	t.Setenv("STORE_BACKEND", "redis")
	if _, err := OpenStore(context.Background()); !errors.Is(err, ErrUnknownBackend) {
		t.Fatalf("OpenStore error %v, want ErrUnknownBackend", err)
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}
