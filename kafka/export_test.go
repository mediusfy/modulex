package kafka

import "time"

// WithBatchBudget sets how long a durable subscription handles one poll
// before rewinding unresolved partitions, so tests need not wait half a
// rebalance timeout.
func WithBatchBudget(d time.Duration) Option {
	return func(e *EventBus) {
		e.batchBudget = d
	}
}
