package kafka_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/kafka"
	"github.com/mediusfy/modulex/workerpool"
)

func TestEventBus_SubscribeWithOptions_Rejects(t *testing.T) {
	seeds := newCluster(t)
	eb := newBus(t, seeds)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	noop := func(context.Context, []byte) error { return nil }

	tests := []struct {
		name    string
		ctx     context.Context
		topic   string
		handler modulex.EventHandler
		opts    workerpool.Options
		wantErr error
	}{
		{name: "empty topic", ctx: context.Background(), topic: "", handler: noop, opts: workerpool.Options{Workers: 1}, wantErr: kafka.ErrEmptyTopic},
		{name: "nil handler", ctx: context.Background(), topic: "t", opts: workerpool.Options{Workers: 1}, wantErr: kafka.ErrNilHandler},
		{name: "zero workers", ctx: context.Background(), topic: "t", handler: noop, wantErr: workerpool.ErrInvalidOptions},
		{name: "negative queue", ctx: context.Background(), topic: "t", handler: noop, opts: workerpool.Options{Workers: 1, QueueCapacity: -1}, wantErr: workerpool.ErrInvalidOptions},
		{name: "cancelled context", ctx: cancelled, topic: "t", handler: noop, opts: workerpool.Options{Workers: 1}, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorIs(t, eb.SubscribeWithOptions(tt.ctx, tt.topic, tt.handler, tt.opts), tt.wantErr)
		})
	}

	closed, err := kafka.NewEventBus(seeds)
	require.NoError(t, err)
	require.NoError(t, closed.Close(context.Background()))
	require.ErrorIs(t, closed.SubscribeWithOptions(context.Background(), "t", noop, workerpool.Options{Workers: 1}), kafka.ErrClosed)
}

func TestEventBus_SubscribeWithOptions_RunsHandlersConcurrently(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)
	eb := newBus(t, seeds)

	const workers = 3
	var inFlight atomic.Int32
	allRunning := make(chan struct{})
	release := make(chan struct{})
	var doneCount atomic.Int32

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, eb.SubscribeWithOptions(ctx, topic, func(context.Context, []byte) error {
		if inFlight.Add(1) == workers {
			close(allRunning)
		}
		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		inFlight.Add(-1)
		doneCount.Add(1)
		return nil
	}, workerpool.Options{Workers: workers, QueueCapacity: workers}))

	for i := range workers {
		require.NoError(t, eb.Publish(context.Background(), topic, []byte{byte('a' + i)}))
	}

	select {
	case <-allRunning:
	case <-time.After(10 * time.Second):
		t.Fatal("handlers did not run concurrently")
	}
	close(release)

	require.Eventually(t, func() bool {
		return doneCount.Load() == workers
	}, 5*time.Second, 20*time.Millisecond)
}

func TestEventBus_SubscribeWithOptions_LogsHandlerFailuresAndPanics(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)

	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logger := slog.New(slog.NewTextHandler(&syncWriter{mu: &logMu, buf: &logBuf}, nil))
	eb := newBus(t, seeds, kafka.WithLogger(logger))

	var count atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	require.NoError(t, eb.SubscribeWithOptions(ctx, topic, func(_ context.Context, payload []byte) error {
		defer count.Add(1)
		if string(payload) == "panic" {
			panic("boom")
		}
		return errors.New("handler failed")
	}, workerpool.Options{Workers: 2, QueueCapacity: 2}))

	require.NoError(t, eb.Publish(context.Background(), topic, []byte("err")))
	require.NoError(t, eb.Publish(context.Background(), topic, []byte("panic")))

	require.Eventually(t, func() bool {
		return count.Load() == 2
	}, 10*time.Second, 20*time.Millisecond)

	require.Eventually(t, func() bool {
		logMu.Lock()
		defer logMu.Unlock()
		s := logBuf.String()
		return bytes.Contains([]byte(s), []byte("handler error")) && bytes.Contains([]byte(s), []byte("boom"))
	}, 5*time.Second, 20*time.Millisecond)
}

func TestEventBus_SubscribeWithOptions_CloseDrainsAcceptedWork(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)

	eb, err := kafka.NewEventBus(seeds)
	require.NoError(t, err)

	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool

	require.NoError(t, eb.SubscribeWithOptions(context.Background(), topic, func(context.Context, []byte) error {
		close(started)
		<-release
		finished.Store(true)
		return nil
	}, workerpool.Options{Workers: 1, QueueCapacity: 1}))

	require.NoError(t, eb.Publish(context.Background(), topic, []byte("msg")))

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not start")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- eb.Close(context.Background())
	}()

	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before accepted handler finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-closeDone)
	require.True(t, finished.Load())
}

func TestEventBus_SubscribeWithOptions_CloseTimeoutKeepsTrackingUntilWorkerExits(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)

	eb, err := kafka.NewEventBus(seeds)
	require.NoError(t, err)

	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	var exited atomic.Bool

	require.NoError(t, eb.SubscribeWithOptions(context.Background(), topic, func(ctx context.Context, _ []byte) error {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		exited.Store(true)
		return nil
	}, workerpool.Options{Workers: 1, QueueCapacity: 1}))

	require.NoError(t, eb.Publish(context.Background(), topic, []byte("slow")))
	<-started

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	require.ErrorIs(t, eb.Close(shortCtx), context.DeadlineExceeded)
	<-cancelled
	require.False(t, exited.Load())

	secondClose := make(chan error, 1)
	go func() {
		secondClose <- eb.Close(context.Background())
	}()

	select {
	case err := <-secondClose:
		t.Fatalf("second Close returned before worker exited: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-secondClose)
	require.True(t, exited.Load())
}

func TestEventBus_SubscribeWithOptions_ContextCancelStopsPool(t *testing.T) {
	seeds := newCluster(t)
	topic := topicName(t)
	createTopic(t, seeds, topic)

	eb, err := kafka.NewEventBus(seeds)
	require.NoError(t, err)

	var count atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, eb.SubscribeWithOptions(ctx, topic, func(context.Context, []byte) error {
		count.Add(1)
		return nil
	}, workerpool.Options{Workers: 2}))

	require.NoError(t, eb.Publish(context.Background(), topic, []byte("before-cancel")))
	require.Eventually(t, func() bool {
		return count.Load() == 1
	}, 5*time.Second, 20*time.Millisecond)

	cancel()
	require.NoError(t, eb.Publish(context.Background(), topic, []byte("after-cancel")))
	require.NoError(t, eb.Close(context.Background()))
	require.Equal(t, int32(1), count.Load())
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
