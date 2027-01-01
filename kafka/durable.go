package kafka

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/mediusfy/modulex"
	"github.com/mediusfy/modulex/internal/backoff"
	"github.com/mediusfy/modulex/internal/handlerpanic"
)

// outcome is how resolve left a record.
type outcome int

const (
	// resolved: the record was acked or dead-lettered, and marked.
	resolved outcome = iota
	// waiting: the record is due for another attempt (a Nack retry or a
	// dead-letter write) at its retryState.notBefore. The caller rewinds its
	// partition to it and goes on with other partitions.
	waiting
	// yielded: the poll's time budget ran out. The caller rewinds the
	// partition to the record.
	yielded
	// stopped: the subscription ended. The record is not resolved.
	stopped
)

// retryState is what a durable subscription remembers about the record at
// the head of a partition while it retries it, so that the record keeps its
// attempt count and backoff when it is fetched again after a rewind.
type retryState struct {
	offset     int64
	attempt    int
	tries      int // handler calls and dead-letter writes, for progress
	backoff    time.Duration
	notBefore  time.Time
	deadLetter bool
	// pending receives the result of the dead-letter write in flight, if
	// any. The write runs in the background so that a slow or unavailable
	// dead-letter topic holds back only this partition.
	pending chan error
}

type partitionKey struct {
	topic     string
	partition int32
}

// durableSub is what a durable subscription's loop works with besides its
// contexts.
type durableSub struct {
	cl      *kgo.Client
	group   string
	handler modulex.DurableHandler
	states  map[partitionKey]*retryState
}

// pass is the result of handling one poll.
type pass struct {
	rewind   map[string]map[int32]kgo.EpochOffset
	wakeAt   time.Time // earliest notBefore among waiting records
	progress bool      // a handler ran or a dead-letter write was tried
	stopped  bool
	// resume holds, once stopped, the first unresolved record of each
	// unfinished partition.
	resume map[string]map[int32]kgo.EpochOffset
}

func (p *pass) waitUntil(t time.Time) {
	if p.wakeAt.IsZero() || t.Before(p.wakeAt) {
		p.wakeAt = t
	}
}

// setOffset records rec's position in m, creating the maps as needed.
func setOffset(m *map[string]map[int32]kgo.EpochOffset, rec *kgo.Record) {
	if *m == nil {
		*m = make(map[string]map[int32]kgo.EpochOffset)
	}
	if (*m)[rec.Topic] == nil {
		(*m)[rec.Topic] = make(map[int32]kgo.EpochOffset)
	}
	(*m)[rec.Topic][rec.Partition] = kgo.EpochOffset{Epoch: rec.LeaderEpoch, Offset: rec.Offset}
}

// durableLoop handles a durable subscription's records.
//
// The client blocks rebalances while a poll's records are handled
// (kgo.BlockRebalanceOnPoll), so that a partition is never handed to
// another member mid-record. Nothing waits inside that block for long:
//
//   - A record that must wait (a Nack backoff, or a dead-letter write to
//     retry) has its partition rewound to it with SetOffsets, and the other
//     partitions carry on. Only when no partition made progress does the
//     loop sleep, until the earliest wait ends.
//   - Handling one poll is bounded by batchBudget (half the rebalance
//     timeout by default). When it runs out, unfinished partitions are
//     rewound the same way.
//
// Either way the record is fetched again, by this member or by the
// partition's new owner, with nothing skipped and partition order kept.
func (e *EventBus) durableLoop(ctx, handlerCtx context.Context, cl *kgo.Client, group string, handler modulex.DurableHandler) {
	budget := e.batchBudget
	if budget <= 0 {
		budget = defaultBatchBudget(cl)
	}
	sub := &durableSub{cl: cl, group: group, handler: handler, states: make(map[partitionKey]*retryState)}
	for {
		fetches, ok := e.poll(ctx, cl, slog.String(logKeyGroup, group))
		if !ok {
			return
		}
		budgetCtx, cancel := context.WithTimeout(ctx, budget)
		res := e.handleFetches(ctx, budgetCtx, handlerCtx, sub, fetches)
		if !res.stopped && !res.progress && !res.wakeAt.IsZero() {
			backoff.Sleep(budgetCtx, time.Until(res.wakeAt))
		}
		cancel()
		if !res.stopped && ctx.Err() != nil && len(res.rewind) > 0 {
			// Stopped while records waited (in a retry sleep, or after a
			// Nack as ctx ended): keep their place for a restart, as
			// handleFetches does when it sees the stop itself.
			cl.MarkCommitOffsets(res.rewind)
		}
		if res.stopped || ctx.Err() != nil {
			return
		}
		if len(res.rewind) > 0 {
			// Mark unresolved offsets before allowing rebalances so a ReplayNew
			// group handing off a partition does not skip a waiting record.
			cl.MarkCommitOffsets(res.rewind)
			cl.SetOffsets(res.rewind)
		}
		cl.AllowRebalance()
	}
}

// handleFetches resolves fetches partition by partition, in order.
//
// If the subscription stops, it marks each unfinished partition at its
// first unresolved record. That commit is what lets a restart resume there:
// without it, a group with no committed offsets would start again from its
// reset offset, and with modulex.ReplayNew skip the record.
func (e *EventBus) handleFetches(ctx, budgetCtx, handlerCtx context.Context, sub *durableSub, fetches kgo.Fetches) pass {
	var res pass
	fetches.EachPartition(func(p kgo.FetchTopicPartition) {
		e.handlePartition(ctx, budgetCtx, handlerCtx, sub, p, &res)
	})
	if res.stopped {
		// Partitions handled before the stop was seen may hold a record
		// left waiting (a Nack as ctx ended): keep their place too.
		sub.cl.MarkCommitOffsets(res.resume)
		if len(res.rewind) > 0 {
			sub.cl.MarkCommitOffsets(res.rewind)
		}
		return res
	}
	if budgetCtx.Err() != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "durable poll ran out of time; rewinding unresolved partitions so rebalances can proceed",
			slog.String(logKeyGroup, sub.group), slog.Int(logKeyPartitions, countPartitions(res.rewind)))
	}
	return res
}

// handlePartition resolves p's records in order until one is left
// unresolved, which it records in res: to rewind to, or, once stopped, to
// resume at.
func (e *EventBus) handlePartition(ctx, budgetCtx, handlerCtx context.Context, sub *durableSub, p kgo.FetchTopicPartition, res *pass) {
	key := partitionKey{p.Topic, p.Partition}
	for _, rec := range p.Records {
		switch e.step(ctx, budgetCtx, handlerCtx, sub, key, rec, res) {
		case resolved:
			delete(sub.states, key)
		case stopped:
			res.stopped = true
			setOffset(&res.resume, rec)
			return
		default:
			setOffset(&res.rewind, rec)
			return
		}
	}
}

// step resolves rec if the subscription is still running and the poll's
// budget allows, noting progress and wake-up times in res.
func (e *EventBus) step(ctx, budgetCtx, handlerCtx context.Context, sub *durableSub, key partitionKey, rec *kgo.Record, res *pass) outcome {
	if res.stopped || ctx.Err() != nil {
		return stopped
	}
	if budgetCtx.Err() != nil {
		return yielded
	}
	st := e.stateFor(sub.states, key, rec.Offset)
	tries := st.tries
	out := e.resolve(ctx, budgetCtx, handlerCtx, sub, rec, st)
	res.progress = res.progress || st.tries != tries
	if out == waiting {
		res.waitUntil(st.notBefore)
	}
	return out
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
// elsewhere, or the partition was reassigned and came back). There is at
// most one state per partition.
func (e *EventBus) stateFor(states map[partitionKey]*retryState, key partitionKey, offset int64) *retryState {
	st := states[key]
	if st == nil || st.offset != offset {
		st = &retryState{offset: offset, backoff: e.retryBackoff}
		states[key] = st
	}
	return st
}

// resolve takes rec as far as it can without waiting: it calls handler
// (unless rec is already bound for the dead-letter topic) and, on
// DeadLetter or when attempts run out, writes the dead-letter record. It
// marks rec for commit once rec is acked or dead-lettered. When rec must be
// retried later, it records when in st and returns waiting.
func (e *EventBus) resolve(ctx, budgetCtx, handlerCtx context.Context, sub *durableSub, rec *kgo.Record, st *retryState) outcome {
	attrs := []any{
		slog.String(logKeyTopic, rec.Topic),
		slog.String(logKeyGroup, sub.group),
		slog.Int(logKeyPartition, int(rec.Partition)),
		slog.Int64(logKeyOffset, rec.Offset),
	}
	if st.pending == nil && time.Now().Before(st.notBefore) {
		return waiting
	}
	callCtx := handlerCtx
	if deadline, ok := budgetCtx.Deadline(); ok {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithDeadline(handlerCtx, deadline)
		defer cancel()
	}
	msgCtx := recordContext(callCtx, rec)
	if !st.deadLetter {
		st.attempt++
		st.tries++
		decision := e.runDurable(msgCtx, sub.handler, modulex.DurableMessage{
			Payload:       rec.Value,
			Redelivered:   st.attempt > 1,
			DeliveryCount: st.attempt,
		})
		switch {
		case decision == modulex.Ack:
			sub.cl.MarkCommitRecords(rec)
			return resolved
		case decision == modulex.DeadLetter || st.attempt >= e.maxDeliver:
			st.deadLetter = true
			st.backoff = e.retryBackoff
		default:
			e.logger.WarnContext(msgCtx, "message nacked, retrying", append(attrs, slog.Int(logKeyAttempt, st.attempt))...)
			st.notBefore = time.Now().Add(st.backoff)
			st.backoff = min(st.backoff*2, maxRetryBackoff)
			return waiting
		}
		if ctx.Err() != nil {
			return stopped
		}
	}
	return e.resolveDeadLetter(ctx, msgCtx, sub.cl, rec, st, attrs)
}

// resolveDeadLetter starts rec's dead-letter write if none is in flight,
// waits briefly for it, and marks rec once it succeeds. A write still in
// flight, or one that failed and must be retried after a backoff, leaves
// rec waiting.
func (e *EventBus) resolveDeadLetter(ctx, msgCtx context.Context, cl *kgo.Client, rec *kgo.Record, st *retryState, attrs []any) outcome {
	attrs = append(attrs, slog.Int(logKeyAttempt, st.attempt))
	if e.deadLetterSuffix == "" {
		e.logger.WarnContext(msgCtx, "message dead-lettered and dropped (no dead-letter topic)", attrs...)
		cl.MarkCommitRecords(rec)
		return resolved
	}
	if st.pending == nil {
		st.tries++
		st.pending = e.deadLetter(ctx, rec, st.attempt)
	}
	if time.Now().Before(st.notBefore) {
		// Poll a still-in-flight write without sleeping again before notBefore.
		select {
		case err := <-st.pending:
			return e.finishDeadLetter(ctx, msgCtx, cl, rec, st, attrs, err)
		default:
			return waiting
		}
	}
	timer := time.NewTimer(deadLetterInlineWait)
	defer timer.Stop()
	select {
	case err := <-st.pending:
		return e.finishDeadLetter(ctx, msgCtx, cl, rec, st, attrs, err)
	case <-timer.C:
		st.notBefore = time.Now().Add(deadLetterInlineWait)
	case <-ctx.Done():
		return stopped
	}
	return waiting
}

func (e *EventBus) finishDeadLetter(ctx, msgCtx context.Context, cl *kgo.Client, rec *kgo.Record, st *retryState, attrs []any, err error) outcome {
	st.pending = nil
	if err == nil {
		e.logger.WarnContext(msgCtx, "message dead-lettered", attrs...)
		cl.MarkCommitRecords(rec)
		return resolved
	}
	if ctx.Err() != nil {
		return stopped
	}
	e.logger.ErrorContext(msgCtx, "failed to publish to dead-letter topic, retrying",
		append(attrs, slog.Any(logKeyError, err))...)
	st.notBefore = time.Now().Add(st.backoff)
	st.backoff = min(st.backoff*2, maxRetryBackoff)
	return waiting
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
			slog.Int(logKeyDecision, int(decision)))
		return modulex.Nack
	}
}

// deadLetter starts writing rec to its dead-letter topic and returns a
// channel that receives the result. ctx is the subscription's: the write
// is abandoned if the subscription stops (an idempotent write the broker
// already has may still land, leaving a duplicate copy if rec is
// dead-lettered again after a restart).
func (e *EventBus) deadLetter(ctx context.Context, rec *kgo.Record, attempts int) chan error {
	done := make(chan error, 1)
	// A fresh record each attempt: producing sets fields such as the
	// partition and timestamp on the record it is given. TryProduce fails
	// at once (kgo.ErrMaxBuffered) rather than block when the producer's
	// buffer is full; the write is then retried after a backoff.
	e.producer.TryProduce(ctx, e.deadLetterRecord(rec, attempts), func(_ *kgo.Record, err error) {
		done <- err
	})
	return done
}

// deadLetterRecord builds the record that dead-letters rec: its key, value
// and headers, plus headers naming where it came from. Incoming headers
// with those reserved names are dropped, so the origin headers cannot be
// spoofed by whoever wrote rec.
func (e *EventBus) deadLetterRecord(rec *kgo.Record, attempts int) *kgo.Record {
	headers := make([]kgo.RecordHeader, 0, len(rec.Headers)+4)
	for _, h := range rec.Headers {
		switch h.Key {
		case HeaderOriginalTopic, HeaderOriginalPartition, HeaderOriginalOffset, HeaderDeliveryCount:
			continue
		}
		headers = append(headers, h)
	}
	headers = append(headers,
		kgo.RecordHeader{Key: HeaderOriginalTopic, Value: []byte(rec.Topic)},
		kgo.RecordHeader{Key: HeaderOriginalPartition, Value: []byte(strconv.Itoa(int(rec.Partition)))},
		kgo.RecordHeader{Key: HeaderOriginalOffset, Value: []byte(strconv.FormatInt(rec.Offset, 10))},
		kgo.RecordHeader{Key: HeaderDeliveryCount, Value: []byte(strconv.Itoa(attempts))},
	)
	return &kgo.Record{
		Topic:   rec.Topic + e.deadLetterSuffix,
		Key:     rec.Key,
		Value:   rec.Value,
		Headers: headers,
	}
}

// deadLetterInlineWait is how long resolve waits for a dead-letter write
// before moving on to other partitions and checking back later.
const deadLetterInlineWait = 100 * time.Millisecond

// defaultBatchBudget is half the client's rebalance timeout, leaving the
// other half for the rebalance itself.
func defaultBatchBudget(cl *kgo.Client) time.Duration {
	if d, ok := cl.OptValue(kgo.RebalanceTimeout).(time.Duration); ok && d > 0 {
		return d / 2
	}
	return defaultRebalanceTimeout / 2
}
