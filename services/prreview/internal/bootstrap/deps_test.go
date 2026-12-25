package bootstrap

import "github.com/mediusfy/modulex/services/prreview/store"

// Compile-time checks that every store backend satisfies the hand-spelled
// Store union. OpenStore already returns Firestore and Postgres as a Store,
// but Memory is not reachable from there, so all three are pinned here.
var (
	_ Store = (*store.Firestore)(nil)
	_ Store = (*store.Postgres)(nil)
	_ Store = (*store.Memory)(nil)
)
