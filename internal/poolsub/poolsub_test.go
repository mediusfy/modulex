package poolsub

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mediusfy/modulex/workerpool"
)

func TestSubscribe(t *testing.T) {
	t.Run("cancelled context returns context error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := Subscribe(ctx, workerpool.Options{Workers: 1}, "test", func(*workerpool.Processor) error {
			t.Fatal("register should not be called")
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid worker options wraps ErrInvalidOptions", func(t *testing.T) {
		err := Subscribe(context.Background(), workerpool.Options{Workers: 0}, "test-sub", func(*workerpool.Processor) error {
			t.Fatal("register should not be called")
			return nil
		})
		if !errors.Is(err, workerpool.ErrInvalidOptions) {
			t.Fatalf("err = %v, want ErrInvalidOptions", err)
		}
		if !strings.Contains(err.Error(), "test-sub: invalid worker options:") {
			t.Fatalf("err = %q, want prefix", err.Error())
		}
	})

	t.Run("register failure closes processor and returns error", func(t *testing.T) {
		wantErr := errors.New("register boom")
		var gotProc *workerpool.Processor
		err := Subscribe(context.Background(), workerpool.Options{Workers: 1}, "test-sub", func(p *workerpool.Processor) error {
			gotProc = p
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if gotProc == nil {
			t.Fatal("gotProc = nil")
		}
		if _, submitErr := gotProc.Submit(context.Background(), func(context.Context) error { return nil }); !errors.Is(submitErr, workerpool.ErrClosed) {
			t.Fatalf("submitErr = %v, want ErrClosed", submitErr)
		}
	})

	t.Run("register success leaves processor open", func(t *testing.T) {
		var gotProc *workerpool.Processor
		err := Subscribe(context.Background(), workerpool.Options{Workers: 1}, "test-sub", func(p *workerpool.Processor) error {
			gotProc = p
			return nil
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if gotProc == nil {
			t.Fatal("gotProc = nil")
		}
		t.Cleanup(func() { _ = gotProc.Close(context.Background()) })

		h, submitErr := gotProc.Submit(context.Background(), func(context.Context) error { return nil })
		if submitErr != nil {
			t.Fatalf("submitErr = %v, want nil", submitErr)
		}
		if waitErr := h.Wait(context.Background()); waitErr != nil {
			t.Fatalf("waitErr = %v, want nil", waitErr)
		}
	})
}
