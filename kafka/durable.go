package kafka

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/handlerpanic"
)

// outcome is how resolve left a record.
type outcome int

const (
	// resolved: the record was acked or dead-lettered, and marked.
	resolved outcome = iota
	// yielded: the poll's time budget ran out first. The record is not
	// marked; the caller rewinds its partition to it.
	yielded
	// stopped: the subscription ended first. The record is not marked and
	// is redelivered after a restart.
	stopped
)

// retryState is what a durable subscription remembers about the record at
// the head of a partition while it retries it, so that a record that yields
// (see durableLoop) keeps its attempt count and backoff when it is
// fetched again.
type retryState struct {
	offset     int64
	attempt    int
	backoff    time.Duration
	notBefore  time.Time
	deadLetter bool
}

type partitionKey struct {
	topic     string
	partition int32
}

// durableLoop handles a durable subscription's records.
//
// The client blocks rebalances while a poll's records are handled
// (kgo.BlockRebalanceOnPoll), so that a partition is never handed to
// another member mid-record. A record can take long to resolve: Nack
// backoffs, or a dead-letter topic that cannot be written. So that the
// block never outlasts the group's rebalance timeout, handling one poll is
// bounded by batchBudget. When it runs out, every partition is rewound to
// its first unresolved record with SetOffsets, rebalances are allowed, and
// polling resumes: the record is fetched again (by this member, or by the
// partition's new owner) with nothing skipped and order kept.
func (e *EventBus) durableLoop(ctx, handlerCtx context.Context, cl *kgo.Client, group string, handler modulex.DurableHandler) {
	budget := e.batchBudget
	if budget <= 0 {
		budget = defaultBatchBudget(cl)
	}
	states := make(map[partitionKey]*retryState)
	for {
		fetches, ok := e.poll(ctx, cl, slog.String(logKeyGroup, group))
		if !ok {
			return
		}
		budgetCtx, cancel := context.WithTimeout(ctx, budget)
		rewind, done := e.handleFetches(ctx, budgetCtx, handlerCtx, cl, group, handler, fetches, states)
		cancel()
		if done {
			return
		}
		if len(rewind) > 0 {
			cl.SetOffsets(rewind)
		}
		cl.AllowRebalance()
	}
}

// handleFetches resolves fetches partition by partition, in order. It
// returns the offsets to rewind to for partitions it did not finish, and
// whether the subscription stopped.
func (e *EventBus) handleFetches(ctx, budgetCtx, handlerCtx context.Context, cl *kgo.Client, group string,
	handler modulex.DurableHandler, fetches kgo.Fetches, states map[partitionKey]*retryState) (map[string]map[int32]kgo.EpochOffset, bool) {
	var rewind map[string]map[int32]kgo.EpochOffset
	done := false
	fetches.EachPartition(func(p kgo.FetchTopicPartition) {
		if done || len(p.Records) == 0 {
			return
		}
		key := partitionKey{p.Topic, p.Partition}
		for _, rec := range p.Records {
			out := stopped
			if ctx.Err() == nil {
				out = yielded
				if budgetCtx.Err() == nil {
					out = e.resolve(ctx, budgetCtx, handlerCtx, cl, group, rec, handler, e.stateFor(states, key, rec.Offset))
				}
			}
			switch out {
			case resolved:
				delete(states, key)
				continue
			case stopped:
				done = true
			case yielded:
				if rewind == nil {
					rewind = make(map[string]map[int32]kgo.EpochOffset)
				}
				if rewind[p.Topic] == nil {
					rewind[p.Topic] = make(map[int32]kgo.EpochOffset)
				}
				rewind[p.Topic][p.Partition] = kgo.EpochOffset{Epoch: rec.LeaderEpoch, Offset: rec.Offset}
			}
			return
		}
	})
	if done {
		return nil, true
	}
	if len(rewind) > 0 {
		e.logger.WarnContext(ctx, "durable poll ran out of time; rewinding unresolved partitions so rebalances can proceed",
			slog.String(logKeyGroup, group), slog.Int("partitions", countPartitions(rewind)))
	}
	return rewind, false
}

func countPartitions(m map[string]map[int32]kgo.EpochOffset) int {
	n := 0
	for _, ps := range m {
		n += len(ps)
	}
	return n
}

// stateFor returns the retry state of the record at offset at the head of
// key, starting afresh if the head has moved (the record was resolved
// elsewhere, or the partition was reassigned and came back).
func (e *EventBus) stateFor(states map[partitionKey]*retryState, key partitionKey, offset int64) *retryState {
	st := states[key]
	if st == nil || st.offset != offset {
		st = &retryState{offset: offset, backoff: e.retryBackoff}
		states[key] = st
	}
	return st
}

// resolve runs handler on rec until it is acked or dead-lettered, then marks
// rec for commit. Retry waits and dead-letter writes are bounded by
// budgetCtx; st carries the attempt count and backoff across yields.
func (e *EventBus) resolve(ctx, budgetCtx, handlerCtx context.Context, cl *kgo.Client, group string,
	rec *kgo.Record, handler modulex.DurableHandler, st *retryState) outcome {
	attrs := []any{
		slog.String(logKeyTopic, rec.Topic),
		slog.String(logKeyGroup, group),
		slog.Int(logKeyPartition, int(rec.Partition)),
		slog.Int64(logKeyOffset, rec.Offset),
	}
	for {
		if out, ok := waitUntil(ctx, budgetCtx, st.notBefore); !ok {
			return out
		}
		msgCtx := recordContext(handlerCtx, rec)
		if !st.deadLetter {
			st.attempt++
			decision := e.runDurable(msgCtx, handler, modulex.DurableMessage{
				Payload:       rec.Value,
				Redelivered:   st.attempt > 1,
				DeliveryCount: st.attempt,
			})
			switch {
			case decision == modulex.Ack:
				cl.MarkCommitRecords(rec)
				return resolved
			case decision == modulex.DeadLetter || st.attempt >= e.maxDeliver:
				st.deadLetter = true
				st.backoff = e.retryBackoff
			default:
				e.logger.WarnContext(msgCtx, "message nacked, retrying", append(attrs, slog.Int(logKeyAttempt, st.attempt))...)
				st.notBefore = time.Now().Add(st.backoff)
				st.backoff = min(st.backoff*2, maxRetryBackoff)
				continue
			}
		}
		err := e.deadLetter(budgetCtx, rec, st.attempt)
		if err == nil {
			msg := "message dead-lettered"
			if e.deadLetterSuffix == "" {
				msg = "message dead-lettered and dropped (no dead-letter topic)"
			}
			e.logger.WarnContext(msgCtx, msg, append(attrs, slog.Int(logKeyAttempt, st.attempt))...)
			cl.MarkCommitRecords(rec)
			return resolved
		}
		switch {
		case ctx.Err() != nil:
			return stopped
		case budgetCtx.Err() != nil:
			return yielded
		}
		e.logger.ErrorContext(msgCtx, "failed to publish to dead-letter topic, retrying",
			append(attrs, slog.Any(logKeyError, err))...)
		st.notBefore = time.Now().Add(st.backoff)
		st.backoff = min(st.backoff*2, maxRetryBackoff)
	}
}

// waitUntil waits until t. It reports false, with the outcome, if ctx (the
// subscription) or budgetCtx (the poll's budget) ends first; it checks ctx
// even when there is nothing to wait for, so that no handler attempt starts
// after the subscription stops.
func waitUntil(ctx, budgetCtx context.Context, t time.Time) (outcome, bool) {
	if d := time.Until(t); d > 0 {
		sleep(budgetCtx, d)
	}
	switch {
	case ctx.Err() != nil:
		return stopped, false
	case budgetCtx.Err() != nil:
		return yielded, false
	}
	return resolved, true
}

// runDurable calls handler, treating a panic or an out-of-range decision as
// Nack.
func (e *EventBus) runDurable(ctx context.Context, handler modulex.DurableHandler, msg modulex.DurableMessage) modulex.AckDecision {
	decision := modulex.Nack
	err := handlerpanic.Recover(func() error {
		decision = handler(ctx, msg)
		return nil
	})
	if err != nil {
		e.logger.ErrorContext(ctx, "durable handler panicked, treating as nack", slog.Any(logKeyError, err))
		return modulex.Nack
	}
	switch decision {
	case modulex.Ack, modulex.Nack, modulex.DeadLetter:
		return decision
	default:
		e.logger.ErrorContext(ctx, "durable handler returned an unknown decision, treating as nack",
			slog.Int("decision", int(decision)))
		return modulex.Nack
	}
}

// deadLetter writes rec to its dead-letter topic once. With no dead-letter
// topic configured it writes nothing and succeeds, so the record is
// dropped.
func (e *EventBus) deadLetter(ctx context.Context, rec *kgo.Record, attempts int) error {
	if e.deadLetterSuffix == "" {
		return nil
	}
	// A fresh record each attempt: producing sets fields such as the
	// partition and timestamp on the record it is given.
	return e.producer.ProduceSync(ctx, e.deadLetterRecord(rec, attempts)).FirstErr()
}

// deadLetterRecord builds the record that dead-letters rec: its key, value
// and headers, plus headers naming where it came from.
func (e *EventBus) deadLetterRecord(rec *kgo.Record, attempts int) *kgo.Record {
	return &kgo.Record{
		Topic: rec.Topic + e.deadLetterSuffix,
		Key:   rec.Key,
		Value: rec.Value,
		Headers: append(append([]kgo.RecordHeader(nil), rec.Headers...),
			kgo.RecordHeader{Key: HeaderOriginalTopic, Value: []byte(rec.Topic)},
			kgo.RecordHeader{Key: HeaderOriginalPartition, Value: []byte(strconv.Itoa(int(rec.Partition)))},
			kgo.RecordHeader{Key: HeaderOriginalOffset, Value: []byte(strconv.FormatInt(rec.Offset, 10))},
			kgo.RecordHeader{Key: HeaderDeliveryCount, Value: []byte(strconv.Itoa(attempts))},
		),
	}
}

// defaultBatchBudget is half the client's rebalance timeout, leaving the
// other half for the rebalance itself.
func defaultBatchBudget(cl *kgo.Client) time.Duration {
	if d, ok := cl.OptValue(kgo.RebalanceTimeout).(time.Duration); ok && d > 0 {
		return d / 2
	}
	return defaultRebalanceTimeout / 2
}
