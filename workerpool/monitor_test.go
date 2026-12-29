package workerpool

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestMonitorTracksProcessorsUntilDrained(t *testing.T) {
	ctx := context.Background()
	mon := NewMonitor()

	if got := mon.Snapshot(); got == nil || len(got) != 0 {
		t.Fatalf("empty monitor Snapshot() = %#v, want empty non-nil slice", got)
	}

	release := make(chan struct{})
	started := make(chan struct{})
	busy, err := New(Options{Workers: 1, QueueCapacity: 2, Name: "orders", Monitor: mon})
	if err != nil {
		t.Fatal(err)
	}
	idle, err := New(Options{Workers: 3, Name: "audit", Monitor: mon})
	if err != nil {
		t.Fatal(err)
	}
	unmonitored, err := New(Options{Workers: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unmonitored.Close(ctx) })

	h, err := busy.Submit(ctx, func(context.Context) error {
		close(started)
		<-release
		return errors.New("handler failed")
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	queued, err := busy.Submit(ctx, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	snap := mon.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("Snapshot() has %d entries, want 2 (unmonitored processor excluded): %#v", len(snap), snap)
	}
	if snap[0].Name != "audit" || snap[1].Name != "orders" {
		t.Fatalf("Snapshot() order = %q, %q, want audit, orders", snap[0].Name, snap[1].Name)
	}
	orders := snap[1].Stats
	if orders.Workers != 1 || orders.QueueCapacity != 2 || orders.Running != 1 || orders.Queued != 1 || orders.Accepted != 2 {
		t.Fatalf("orders stats = %+v, want workers 1, capacity 2, running 1, queued 1, accepted 2", orders)
	}

	total := mon.Total()
	if total.Workers != 4 || total.QueueCapacity != 2 || total.Accepted != 2 {
		t.Fatalf("Total() = %+v, want workers 4, capacity 2, accepted 2", total)
	}

	// Closing starts a drain; the processor stays visible until it finishes.
	closeCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if err := busy.Close(closeCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close with a blocked task = %v, want deadline exceeded", err)
	}
	if got := len(mon.Snapshot()); got != 2 {
		t.Fatalf("Snapshot() during drain has %d entries, want 2", got)
	}

	close(release)
	if err := h.Wait(ctx); err == nil {
		t.Fatal("blocked task Wait() = nil, want its error")
	}
	if err := queued.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if err := busy.Close(ctx); err != nil {
		t.Fatal(err)
	}
	snap = mon.Snapshot()
	if len(snap) != 1 || snap[0].Name != "audit" {
		t.Fatalf("Snapshot() after drain = %#v, want only audit", snap)
	}
	if err := idle.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(mon.Snapshot()); got != 0 {
		t.Fatalf("Snapshot() after closing everything has %d entries, want 0", got)
	}
}

func TestMonitorSnapshotOrdersDuplicateNamesByRegistration(t *testing.T) {
	ctx := context.Background()
	var mon Monitor // zero value is usable
	a, err := New(Options{Workers: 1, Name: "same", Monitor: &mon})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(Options{Workers: 2, Name: "same", Monitor: &mon})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = a.Close(ctx)
		_ = b.Close(ctx)
	})

	snap := mon.Snapshot()
	if len(snap) != 2 || snap[0].Workers != 1 || snap[1].Workers != 2 {
		t.Fatalf("Snapshot() = %#v, want registration order for equal names", snap)
	}
}

func TestProcessorStatsJSONHasNoPayload(t *testing.T) {
	mon := NewMonitor()
	p, err := New(Options{Workers: 1, QueueCapacity: 1, Name: "orders", Monitor: mon})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close(context.Background()) })

	b, err := json.Marshal(mon.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"name":"orders","workers":1,"queue_capacity":1,"queued":0,"running":0,"accepted":0,"completed":0,"failed":0,"rejected":0}]`
	if string(b) != want {
		t.Fatalf("JSON = %s, want %s", b, want)
	}
}

func TestMonitorConcurrentUse(t *testing.T) {
	ctx := context.Background()
	mon := NewMonitor()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			p, err := New(Options{Workers: 1, Name: "x", Monitor: mon})
			if err != nil {
				t.Error(err)
				return
			}
			_ = mon.Snapshot()
			_ = mon.Total()
			if err := p.Close(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := len(mon.Snapshot()); got != 0 {
		t.Fatalf("Snapshot() after all closed has %d entries, want 0", got)
	}
}
