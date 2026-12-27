package nats

import "github.com/mediusfy/modulex/workerpool"

// ProcessorStats returns the stats of each SubscribeWithOptions pool, so
// tests can wait until the pool has accepted a message.
func (n *EventBus) ProcessorStats() []workerpool.Stats {
	n.subsMu.Lock()
	defer n.subsMu.Unlock()
	stats := make([]workerpool.Stats, 0, len(n.processors))
	for _, p := range n.processors {
		stats = append(stats, p.Stats())
	}
	return stats
}
