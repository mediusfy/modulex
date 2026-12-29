package workerpool

import (
	"cmp"
	"slices"
	"sync"
)

// Monitor collects Stats from every Processor created with Options.Monitor
// pointing at it. A processor joins when New returns it and leaves once
// Close has fully drained it, so a snapshot taken during shutdown still
// shows the work that is draining. The zero value is ready to use, and a
// Monitor is safe for concurrent use.
//
// One Monitor is typically shared by every subscription of an application
// and read by a metrics exporter or a diagnostics endpoint.
type Monitor struct {
	mu    sync.Mutex
	seq   uint64
	procs map[*Processor]monitored
}

type monitored struct {
	name string
	seq  uint64
}

// ProcessorStats is one processor's entry in a Monitor snapshot.
type ProcessorStats struct {
	Name string `json:"name"`
	Stats
}

// NewMonitor returns an empty Monitor. It is equivalent to new(Monitor).
func NewMonitor() *Monitor {
	return &Monitor{}
}

func (m *Monitor) add(p *Processor, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.procs == nil {
		m.procs = make(map[*Processor]monitored)
	}
	m.seq++
	m.procs[p] = monitored{name: name, seq: m.seq}
}

func (m *Monitor) remove(p *Processor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.procs, p)
}

// Snapshot returns the current Stats of every registered processor, sorted
// by Name and, for equal names, by registration order. It never returns
// nil.
func (m *Monitor) Snapshot() []ProcessorStats {
	m.mu.Lock()
	type entry struct {
		p *Processor
		monitored
	}
	entries := make([]entry, 0, len(m.procs))
	for p, info := range m.procs {
		entries = append(entries, entry{p: p, monitored: info})
	}
	m.mu.Unlock()

	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.seq, b.seq))
	})
	out := make([]ProcessorStats, len(entries))
	for i, e := range entries {
		out[i] = ProcessorStats{Name: e.name, Stats: e.p.Stats()}
	}
	return out
}

// Total returns the sum of every registered processor's Stats, for a single
// application-wide gauge set.
func (m *Monitor) Total() Stats {
	var total Stats
	for _, ps := range m.Snapshot() {
		total.Workers += ps.Workers
		total.QueueCapacity += ps.QueueCapacity
		total.Queued += ps.Queued
		total.Running += ps.Running
		total.Accepted += ps.Accepted
		total.Completed += ps.Completed
		total.Failed += ps.Failed
		total.Rejected += ps.Rejected
	}
	return total
}
