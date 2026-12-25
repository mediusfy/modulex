package receiver

import (
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/store"
)

// Compile-time checks that the production and in-memory implementations
// satisfy the interfaces the receiver declares for them.
var (
	_ DedupStore = (*store.Memory)(nil)
	_ DedupStore = (*store.Firestore)(nil)
	_ DedupStore = (*store.Postgres)(nil)

	_ Enqueuer = (*queue.Memory)(nil)
	_ Enqueuer = (*queue.CloudTasks)(nil)
	_ Enqueuer = (*queue.NATS)(nil)
)
