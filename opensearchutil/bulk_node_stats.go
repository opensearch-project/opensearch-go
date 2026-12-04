// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchutil

import (
	"math"
	"slices"
	"sync/atomic"
	"time"
)

// unknownName is the name String gives a value of an enumeration it does not know.
const unknownName = "unknown"

// HoldReduction is why a node's hold window was halved; it indexes
// [BulkTargetStats].HoldReductions.
type HoldReduction int

const (
	// HoldReductionRejected is a 429 from the node.
	HoldReductionRejected HoldReduction = iota
	// HoldReductionSojourn is a buffer that waited in the bulk client, from being
	// sealed to being sent, longer than a request to the node takes.
	HoldReductionSojourn

	numHoldReductions = 2
)

// String returns the reduction's name, as metrics label it: "rejected" or
// "sojourn".
func (r HoldReduction) String() string {
	switch r {
	case HoldReductionRejected:
		return "rejected"
	case HoldReductionSojourn:
		return "sojourn"
	default:
		return unknownName
	}
}

// BulkTargetStats is the bulk client's reading of one node it writes to. It is what
// [BulkIndexerStats.TargetWindow], [BulkIndexerStats.BufferSize] and
// [BulkIndexerStats.Slowdown] summarize across the nodes, with the node's own
// load beside it, so a caller can name the node an outlier is.
type BulkTargetStats struct {
	// Name is the node's name. It is empty for the one node that stands for the
	// cluster when the bulk client has no shard router.
	Name string

	// InFlightRequests is the requests out to the node (GAUGE, requests), and
	// InFlightBytes their size (GAUGE, bytes).
	InFlightRequests uint64
	InFlightBytes    uint64
	// QueuedBuffers is the node's sealed buffers not yet sent (GAUGE, buffers).
	QueuedBuffers uint64
	// HeldBytes is everything the bulk client holds for the node: open buffers, queued
	// buffers and requests out (GAUGE, bytes).
	HeldBytes uint64
	// HoldWindow is the most the bulk client lets itself hold for the node before
	// Add waits for the node to drain some of it: its congestion window on held
	// bytes, which a 429, or buffers queued longer than a request to the node takes,
	// halves (GAUGE, bytes). It is MaxMemoryBytes until the node has shown a queue.
	HoldWindow uint64
	// HoldReductions counts the times the node's hold window was halved, by cause:
	// HoldReductions[HoldReductionRejected] for a 429 from the node, and
	// HoldReductions[HoldReductionSojourn] for a buffer that waited in the bulk
	// client longer than a request to the node takes (COUNTER, reductions). Sojourn
	// reductions that keep coming say the bulk client is taking documents for the
	// node faster than it drains them.
	HoldReductions [numHoldReductions]uint64
	// NumBlockedAdds counts the Add calls that waited for the node's hold window
	// (COUNTER, calls). It is a part of BulkIndexerStats.NumNodeBlockedAdds.
	NumBlockedAdds uint64
	// BlockedAddDuration is the total time the Add calls in NumBlockedAdds waited
	// (COUNTER, as a time.Duration). It is a part of
	// BulkIndexerStats.NodeBlockedAddDuration.
	BlockedAddDuration time.Duration
	// NumRequests counts the buffers sent to the node (COUNTER, requests). Retries
	// of a buffer are not counted again.
	NumRequests uint64
	// SojournNanos is the total time the node's buffers waited in the bulk client,
	// from being sealed to being sent (COUNTER, nanoseconds). Divided by
	// NumRequests it is the mean time a full buffer queues here: the client side of
	// the node's latency.
	SojournNanos uint64
	// MaxSojournNanos is the longest one of the node's buffers waited in the bulk
	// client before it was sent (nanoseconds, never decreases).
	MaxSojournNanos uint64

	// RequestLimit is the most requests the node may have out at once, 0 for no
	// limit (GAUGE, requests): two at the node for each of its WriteThreads, over
	// ServerShare.
	RequestLimit uint64
	// ServerShare is the share of a request's time it spends at the node, from the
	// took of its responses (GAUGE, ratio). It is 1 when the wire costs nothing,
	// and 0 until a response has said.
	ServerShare float64
	// WriteThreads is the size of the node's write thread pool as the node reports
	// it, 0 until it does (GAUGE, threads).
	WriteThreads uint64
	// WindowBytes is the node's byte window, the most the bulk client will have out
	// to it, in bytes, which Window gives as a fraction of its ceiling (GAUGE,
	// bytes).
	WindowBytes uint64

	// NumRejections counts the node's requests answered with a 429 (COUNTER,
	// requests).
	NumRejections uint64

	// Window is the node's byte window as a fraction of its ceiling, where 1 is
	// wide open; BufferSize is the size of the node's shard buffers as a fraction
	// of the most they get; Slowdown is how much longer than expected the node
	// takes for its requests, where 0 is as expected (GAUGE, ratio each).
	Window     float64
	BufferSize float64
	Slowdown   float64
}

// nodeAtomicStats holds a node's statistics as atomics: a copy of each of the
// node's fields that GetTargetStats reports and the scheduler's lock guards, and
// the count of the node's rejections. A copy is stored with the lock held, where
// the scheduler changes the field, and loaded without it.
type nodeAtomicStats struct {
	inflight, queued, flightBytes atomic.Int64
	rejections                    atomic.Uint64
	window, bufferSize, slowdown  atomic.Uint64

	holdWindow      atomic.Int64
	holdReductions  [numHoldReductions]atomic.Uint64
	windowBytes     atomic.Int64
	requestLimit    atomic.Int64
	writeThreads    atomic.Int64
	serverShare     atomic.Uint64
	blockedAdds     atomic.Uint64
	blockedNanos    atomic.Uint64
	requests        atomic.Uint64
	sojournNanos    atomic.Uint64
	maxSojournNanos atomic.Uint64
}

// storeStats copies the node's fields into its atomic statistics. It must be
// called with the scheduler's lock held, after any of the fields changes.
func (ns *nodeState) storeStats() {
	ns.stats.inflight.Store(int64(ns.inflight))
	ns.stats.queued.Store(int64(ns.queued))
	ns.stats.flightBytes.Store(ns.flightBytes)
	if ns.hold != nil {
		ns.stats.holdWindow.Store(ns.hold.cwnd)
	}
	if ns.windowBytes != nil {
		ns.stats.windowBytes.Store(int64(ns.windowBytes.Size()))
	}
	ns.stats.requestLimit.Store(int64(ns.nodeReqLimit()))
	ns.stats.writeThreads.Store(int64(max(ns.node.pool().MaxWindow, 0)))
	ns.stats.serverShare.Store(math.Float64bits(ns.serverShare))
	ns.stats.window.Store(math.Float64bits(ns.windowBytes.SizeRatio()))
	ns.stats.bufferSize.Store(math.Float64bits(ns.bufferFrac))
	ns.stats.slowdown.Store(math.Float64bits(ns.slowdown))
}

// loadStats returns the node's statistics, each loaded from an atomic.
func (ns *nodeState) loadStats() BulkTargetStats {
	return BulkTargetStats{
		Name:             ns.name,
		InFlightRequests: uint64(max(ns.stats.inflight.Load(), 0)),
		InFlightBytes:    uint64(max(ns.stats.flightBytes.Load(), 0)),
		QueuedBuffers:    uint64(max(ns.stats.queued.Load(), 0)),
		HeldBytes:        uint64(max(ns.held.Load(), 0)),
		HoldWindow:       uint64(max(ns.stats.holdWindow.Load(), 0)),
		HoldReductions: [numHoldReductions]uint64{
			ns.stats.holdReductions[HoldReductionRejected].Load(),
			ns.stats.holdReductions[HoldReductionSojourn].Load(),
		},
		NumBlockedAdds:     ns.stats.blockedAdds.Load(),
		BlockedAddDuration: time.Duration(ns.stats.blockedNanos.Load()), //nolint:gosec // a duration fits int64
		NumRequests:        ns.stats.requests.Load(),
		SojournNanos:       ns.stats.sojournNanos.Load(),
		MaxSojournNanos:    ns.stats.maxSojournNanos.Load(),
		RequestLimit:       uint64(max(ns.stats.requestLimit.Load(), 0)),
		ServerShare:        math.Float64frombits(ns.stats.serverShare.Load()),
		WriteThreads:       uint64(max(ns.stats.writeThreads.Load(), 0)),
		WindowBytes:        uint64(max(ns.stats.windowBytes.Load(), 0)),
		NumRejections:      ns.stats.rejections.Load(),
		Window:             math.Float64frombits(ns.stats.window.Load()),
		BufferSize:         math.Float64frombits(ns.stats.bufferSize.Load()),
		Slowdown:           math.Float64frombits(ns.stats.slowdown.Load()),
	}
}

// addNode adds a node the scheduler has just started using to the list
// GetTargetStats reads. The list is replaced, never changed, so a reader holds a
// list no writer touches. It must be called with the scheduler's lock held.
func (s *scheduler) addNode(ns *nodeState) {
	var list []*nodeState
	if old := s.nodeList.Load(); old != nil {
		list = *old
	}
	list = append(slices.Clip(list), ns)
	s.nodeList.Store(&list)
}

// GetTargetStats loads the statistics of each node into dst; see [BulkIndexer].
func (bi *bulkClient) GetTargetStats(dst []BulkTargetStats) []BulkTargetStats {
	dst = dst[:0]
	list := bi.sched.nodeList.Load()
	if list == nil {
		return dst
	}
	for _, ns := range *list {
		dst = append(dst, ns.loadStats())
	}

	return dst
}
