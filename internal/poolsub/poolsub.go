// Package poolsub provides the shared setup and failure-rollback helper for
// EventBus adapters that expose SubscribeWithOptions / SubscribeDurableWithOptions.
package poolsub

import (
	"context"
	"fmt"

	"github.com/mediusfy/modulex/workerpool"
)

// Subscribe validates ctx, constructs a bounded workerpool.Processor from
// options, and passes it to register. If register fails, the processor is
// closed with context.WithoutCancel(ctx) so an empty pool returns at once.
func Subscribe(ctx context.Context, options workerpool.Options, errPrefix string, register func(*workerpool.Processor) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	processor, err := workerpool.New(options)
	if err != nil {
		return fmt.Errorf("%s: invalid worker options: %w", errPrefix, err)
	}
	if err := register(processor); err != nil {
		// Nothing was ever submitted, so Close returns at once; WithoutCancel
		// keeps ctx's values without letting its cancellation cut that short.
		_ = processor.Close(context.WithoutCancel(ctx))
		return err
	}
	return nil
}
