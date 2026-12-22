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

// blockingServer serves path with a handler that signals started and then
// waits for release, on a fresh loopback listener, until the returned
// cancel is called. served receives serve's result.
type blockingServer struct {
	addr    string
	started chan struct{}
	release chan struct{}
	cancel  context.CancelFunc
	served  chan error
	ctxErr  chan error // the request context's error when the handler resumed
}

func startBlockingServer(t *testing.T, path string, timeout time.Duration) *blockingServer {
	t.Helper()
	bs := &blockingServer{
		started: make(chan struct{}),
		release: make(chan struct{}),
		served:  make(chan error, 1),
		ctxErr:  make(chan error, 1),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		close(bs.started)
		<-bs.release
		bs.ctxErr <- r.Context().Err()
		_, _ = io.WriteString(w, "done")
	})
	ln := listen(t)
	bs.addr = ln.Addr().String()
	var ctx context.Context
	ctx, bs.cancel = context.WithCancel(context.Background())
	t.Cleanup(bs.cancel)
	go func() { bs.served <- serve(ctx, ln, newServer(mux), slog.New(slog.DiscardHandler), timeout) }()
	return bs
}

type getResult struct {
	body string
	err  error
}

// get requests path from bs in the background.
func (bs *blockingServer) get(path string) <-chan getResult {
	got := make(chan getResult, 1)
	go func() {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+bs.addr+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- getResult{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		got <- getResult{body: string(b), err: err}
	}()
	return got
}

// TestServe_DrainsInFlightRequestOnShutdown is the SIGTERM case: the
// context is cancelled while a request is still running, and that request
// must complete with its real response before serve returns cleanly.
func TestServe_DrainsInFlightRequestOnShutdown(t *testing.T) {
	bs := startBlockingServer(t, "/slow", 5*time.Second)
	got := bs.get("/slow")

	<-bs.started
	bs.cancel() // the shutdown signal arrives mid-request
	select {
	case err := <-bs.served:
		t.Fatalf("serve returned %v before the in-flight request finished", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(bs.release)

	if err := <-bs.ctxErr; err != nil {
		t.Fatalf("request context was cancelled by the shutdown signal: %v", err)
	}
	if r := <-got; r.err != nil || r.body != "done" {
		t.Fatalf("in-flight request: body %q, err %v; want \"done\", nil", r.body, r.err)
	}
	if err := <-bs.served; err != nil {
		t.Fatalf("serve after clean shutdown: %v, want nil", err)
	}
}

// TestServe_ShutdownTimeout reports a request that outlives the shutdown
// window instead of hanging forever.
func TestServe_ShutdownTimeout(t *testing.T) {
	bs := startBlockingServer(t, "/stuck", 50*time.Millisecond)
	defer close(bs.release)
	bs.get("/stuck")

	<-bs.started
	bs.cancel()
	if err := <-bs.served; !errors.Is(err, context.DeadlineExceeded) {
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

func TestRequireEnvs(t *testing.T) {
	t.Setenv("PRREVIEW_TEST_A", "a")
	t.Setenv("PRREVIEW_TEST_B", "b")
	t.Setenv("PRREVIEW_TEST_EMPTY", "")
	if v, err := RequireEnvs("PRREVIEW_TEST_A", "PRREVIEW_TEST_B"); err != nil || len(v) != 2 || v[0] != "a" || v[1] != "b" {
		t.Fatalf("RequireEnvs = %q, %v", v, err)
	}
	if _, err := RequireEnvs("PRREVIEW_TEST_A", "PRREVIEW_TEST_EMPTY"); !errors.Is(err, ErrMissingEnv) {
		t.Fatalf("RequireEnvs error %v, want ErrMissingEnv", err)
	}
}

func TestEnvInt(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int
		wantErr bool
	}{
		{value: "", want: 5},
		{value: "8", want: 8},
		{value: "1", want: 1},
		{value: "0", wantErr: true},
		{value: "-3", wantErr: true},
		{value: "five", wantErr: true},
	} {
		t.Setenv("PRREVIEW_TEST_INT", tc.value)
		got, err := EnvInt("PRREVIEW_TEST_INT", 5, 1)
		if tc.wantErr {
			if !errors.Is(err, ErrInvalidEnv) {
				t.Errorf("EnvInt(%q) error %v, want ErrInvalidEnv", tc.value, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("EnvInt(%q) = %d, %v; want %d", tc.value, got, err, tc.want)
		}
	}
}

func TestEnvDuration(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    time.Duration
		wantErr bool
	}{
		{value: "", want: 20 * time.Minute},
		{value: "90s", want: 90 * time.Second},
		{value: "0s", wantErr: true},
		{value: "-1m", wantErr: true},
		{value: "20", wantErr: true},
	} {
		t.Setenv("PRREVIEW_TEST_DURATION", tc.value)
		got, err := EnvDuration("PRREVIEW_TEST_DURATION", 20*time.Minute)
		if tc.wantErr {
			if !errors.Is(err, ErrInvalidEnv) {
				t.Errorf("EnvDuration(%q) error %v, want ErrInvalidEnv", tc.value, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("EnvDuration(%q) = %v, %v; want %v", tc.value, got, err, tc.want)
		}
	}
}

func TestRun_ExitCode(t *testing.T) {
	if code := Run("test", func(context.Context, *slog.Logger) error { return nil }); code != 0 {
		t.Fatalf("Run(nil error) = %d, want 0", code)
	}
	if code := Run("test", func(context.Context, *slog.Logger) error { return ErrMissingEnv }); code != 1 {
		t.Fatalf("Run(error) = %d, want 1", code)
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
