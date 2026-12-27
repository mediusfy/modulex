package nats_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/eventbustest"
	natsadapter "github.com/mediusfy/modulex/nats"
	"github.com/mediusfy/modulex/workerpool"
)

func TestEventBus_SubscribeWithOptions_Rejects(t *testing.T) {
	conn := connectEmbedded(t)
	eb := natsadapter.NewEventBus(conn)
	t.Cleanup(func() { _ = eb.Close(context.Background()) })
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	noop := func(context.Context, []byte) error { return nil }

	tests := []struct {
		name    string
		ctx     context.Context
		handler modulex.EventHandler
		opts    workerpool.Options
		wantErr error
	}{
		{name: "nil handler", ctx: context.Background(), opts: workerpool.Options{Workers: 1}, wantErr: modulex.ErrHandlerNil},
		{name: "zero workers", ctx: context.Background(), handler: noop, wantErr: workerpool.ErrInvalidOptions},
		{name: "negative queue", ctx: context.Background(), handler: noop, opts: workerpool.Options{Workers: 1, QueueCapacity: -1}, wantErr: workerpool.ErrInvalidOptions},
		{name: "cancelled context", ctx: cancelled, handler: noop, opts: workerpool.Options{Workers: 1}, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorIs(t, eb.SubscribeWithOptions(tt.ctx, "pool.rejects", tt.handler, tt.opts), tt.wantErr)
		})
	}

	t.Run("closed bus", func(t *testing.T) {
		closed := natsadapter.NewEventBus(conn)
		require.NoError(t, closed.Close(context.Background()))
		err := closed.SubscribeWithOptions(context.Background(), "pool.rejects", noop, workerpool.Options{Workers: 1})
		require.ErrorIs(t, err, modulex.ErrEventBusClosed)
	})
}

// Handlers of one subscription run in parallel, never more than Workers at
// once, and every message is handled.
func TestEventBus_SubscribeWithOptions_RunsHandlersConcurrently(t *testing.T) {
	const workers, messages = 3, 9
	conn := connectEmbedded(t)
	eb := natsadapter.NewEventBus(conn)

	var (
		running, peak, handled atomic.Int32
		allIn                  = make(chan struct{})
		once                   sync.Once
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, eb.SubscribeWithOptions(ctx, "pool.parallel", func(context.Context, []byte) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if n == workers {
			once.Do(func() { close(allIn) })
		}
		select {
		case <-allIn:
		case <-time.After(5 * time.Second):
		}
		handled.Add(1)
		return nil
	}, workerpool.Options{Workers: workers, QueueCapacity: workers}))
	require.NoError(t, conn.Flush())

	for i := range messages {
		require.NoError(t, eb.Publish(context.Background(), "pool.parallel", []byte(fmt.Sprint(i))))
	}
	require.Eventually(t, func() bool { return handled.Load() == messages }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(workers), peak.Load(), "more handlers ran at once than Workers allows")
	require.NoError(t, eb.Close(context.Background()))
}

// Handler errors and panics on a pooled subscription are logged, and the
// pool keeps serving later messages.
func TestEventBus_SubscribeWithOptions_LogsHandlerFailures(t *testing.T) {
	conn := connectEmbedded(t)
	var logBuf eventbustest.SyncBuffer
	eb := natsadapter.NewEventBus(conn, natsadapter.WithLogger(slog.New(slog.NewTextHandler(&logBuf, nil))))

	ok := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, eb.SubscribeWithOptions(ctx, "pool.failures", func(_ context.Context, data []byte) error {
		switch string(data) {
		case "fail":
			return errors.New("boom")
		case "panic":
			panic("kaboom")
		default:
			ok <- struct{}{}
			return nil
		}
	}, workerpool.Options{Workers: 1}))
	require.NoError(t, conn.Flush())

	for _, p := range []string{"fail", "panic", "ok"} {
		require.NoError(t, eb.Publish(context.Background(), "pool.failures", []byte(p)))
	}
	select {
	case <-ok:
	case <-time.After(5 * time.Second):
		t.Fatal("pool stopped serving after a failing handler")
	}
	require.NoError(t, eb.Close(context.Background()))
	logs := logBuf.String()
	assert.Equal(t, 2, strings.Count(logs, "handler error"), logs)
	assert.Contains(t, logs, "boom")
	assert.Contains(t, logs, "kaboom")
}

// Close waits for handlers already accepted by the pool, both running and
// queued, before returning.
func TestEventBus_SubscribeWithOptions_CloseDrainsAcceptedWork(t *testing.T) {
	conn := connectEmbedded(t)
	eb := natsadapter.NewEventBus(conn)

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var handled atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, eb.SubscribeWithOptions(ctx, "pool.drain", func(context.Context, []byte) error {
		started <- struct{}{}
		<-release
		handled.Add(1)
		return nil
	}, workerpool.Options{Workers: 1, QueueCapacity: 1}))
	require.NoError(t, conn.Flush())

	require.NoError(t, eb.Publish(context.Background(), "pool.drain", []byte("running")))
	require.NoError(t, eb.Publish(context.Background(), "pool.drain", []byte("queued")))
	recvMsg(t, started, "first handler to start")
	// Core NATS delivers asynchronously: wait until the pool has accepted
	// the queued message too, or Close may unsubscribe before it arrives.
	require.Eventually(t, func() bool {
		stats := eb.ProcessorStats()
		return len(stats) == 1 && stats[0].Accepted == 2
	}, 5*time.Second, 5*time.Millisecond, "pool to accept both messages")

	closed := make(chan error, 1)
	go func() { closed <- eb.Close(context.Background()) }()
	expectNoMsg(t, closed, 100*time.Millisecond, "Close returning while handlers are still pending")
	close(release)
	require.NoError(t, recvMsg(t, closed, "Close to return"))
	assert.Equal(t, int32(2), handled.Load(), "Close must wait for running and queued handlers")
}

// Cancelling the subscription's ctx unsubscribes and stops its pool without
// a Close; goleak in TestMain catches workers left running.
func TestEventBus_SubscribeWithOptions_ContextCancelStopsPool(t *testing.T) {
	conn := connectEmbedded(t)
	eb := natsadapter.NewEventBus(conn)
	t.Cleanup(func() { _ = eb.Close(context.Background()) })

	got := make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, eb.SubscribeWithOptions(ctx, "pool.cancel", func(context.Context, []byte) error {
		got <- struct{}{}
		return nil
	}, workerpool.Options{Workers: 2}))
	require.NoError(t, conn.Flush())
	require.NoError(t, eb.Publish(context.Background(), "pool.cancel", []byte("before")))
	recvMsg(t, got, "message before cancel")

	cancel()
	require.Eventually(t, func() bool {
		_ = eb.Publish(context.Background(), "pool.cancel", []byte("after"))
		select {
		case <-got:
			return false
		case <-time.After(50 * time.Millisecond):
			return true
		}
	}, 5*time.Second, 10*time.Millisecond, "messages still handled after the subscription's ctx ended")
}
