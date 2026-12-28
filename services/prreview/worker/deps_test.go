package worker

import (
	"github.com/mediusfy/modulex/services/prreview/ai"
	"github.com/mediusfy/modulex/services/prreview/engine"
	"github.com/mediusfy/modulex/services/prreview/githubauth"
	"github.com/mediusfy/modulex/services/prreview/queue"
	"github.com/mediusfy/modulex/services/prreview/store"
	"github.com/mediusfy/modulex/services/prreview/tenants"
)

// Compile-time checks that the production and in-memory implementations
// satisfy the interfaces the worker declares for them. These live here,
// beside the interfaces, because the implementing packages no longer
// declare (or import) the abstractions they fulfil.
var (
	_ JobStore = (*store.Memory)(nil)
	_ JobStore = (*store.Firestore)(nil)
	_ JobStore = (*store.Postgres)(nil)
	_ Ledger   = (*store.Memory)(nil)
	_ Ledger   = (*store.Firestore)(nil)
	_ Ledger   = (*store.Postgres)(nil)

	_ Enqueuer = (*queue.Memory)(nil)
	_ Enqueuer = (*queue.CloudTasks)(nil)
	_ Enqueuer = (*queue.NATS)(nil)

	_ TokenMinter   = (*githubauth.AppAuth)(nil)
	_ Commenter     = (*githubauth.RESTCommenter)(nil)
	_ CommentFinder = (*githubauth.RESTCommenter)(nil)
	_ PRReader      = (*githubauth.RESTCommenter)(nil)

	_ Fetcher  = engine.GitFetcher{}
	_ Reviewer = engine.Modulex{}

	_ Commentary = ai.Dispatch{}
	_ Commentary = ai.None{}

	_ TenantResolver = tenants.Static(nil)
	_ TenantResolver = (*tenants.SecretManager)(nil)
)
