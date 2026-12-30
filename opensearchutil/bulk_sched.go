// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchutil

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	sched "github.com/opensearch-project/opensearch-go/v5/internal/scheduler"
)

// idleShardIntervals is how many flush intervals a shard may sit with nothing
// buffered and nothing in flight before the bulk client forgets what it learned about
// it. It bounds the memory the bulk client spends on shards it has stopped writing to.
const idleShardIntervals = 5

// shardKey identifies a shard of an index, the unit whose documents are written
// in order and whose requests are timed.
type shardKey struct {
	index string
	shard int
}

// unplacedKey is the key of the documents that belong to no shard: they share each
// node's sink, and the job's memory counts them as one shard.
func unplacedKey() shardKey {
	return shardKey{shard: -1}
}

// buffer is the documents bound for one bulk request, which carries the
// documents of one shard (or, for documents that belong to no shard, of one node)
// in the order they were added. It is open while documents are still being added
// to it, sealed when it is waiting to be sent, and complete when its request has
// finished.
type buffer struct {
	shard *shardState
	// node is where the request goes: the node hosting the shard when the buffer
	// was started, or the node chosen for documents that belong to no shard.
	node *nodeState
	// items are the documents, kept for their callbacks and serialized into the
	// request body when it is sent.
	items []BulkIndexerItem
	// bytes is the estimated size of the request body, which sizes the buffer.
	bytes int64
	// held is the memory the buffer accounts for: the body, and the item structs
	// that carry the documents to their callbacks.
	held int64

	// dest is the node the request goes to, captured when the buffer is dispatched
	// so that sending it does not read state the scheduler goes on changing.
	dest Node

	// follows, for a buffer of documents that belong to no shard, is the earlier
	// buffer whose documents this one's must come after: each of its documents has
	// the order key of one in follows, which had not finished when it was added. It
	// is not sent before follows has finished, which keeps the documents of one key
	// in order although such buffers are otherwise sent without regard to each
	// other. Only these held documents wait, and the buffer being filled for the
	// rest does not; see followerFor.
	follows *buffer
	// costs are the size and the memory of each item of a buffer that follows
	// another, kept so that its items can join the buffer being filled once the
	// buffer they follow has finished; see rejoin.
	costs []itemCost
	// follower is the buffer still open that holds the documents waiting for this
	// one, or nil.
	follower *buffer
	// finished is set once the buffer's request has completed.
	finished bool

	sealed     bool
	dispatched bool
	// sealedAt is when the buffer was sealed.
	sealedAt time.Time
	// queued is how long the buffer waited in the bulk client, from sealedAt to
	// being sent. The node's hold window reads it as the buffer's sojourn.
	queued time.Duration
	// reductionsAtSend is the node's byte window's NumReductions when the buffer was
	// sent, so that a rejection of a request sent before a reduction does not shrink
	// the window again.
	reductionsAtSend uint64
	// ctx is the context the bulk request runs on.
	ctx context.Context //nolint:containedctx // A buffer carries the context of the flush that sends it.

	done chan struct{}
	err  error
	// waiters counts the Flush calls waiting for the buffer; they receive its
	// error, and OnUnhandledError does not.
	waiters int
}

// itemCost is what one item adds to its buffer: size, the estimated size of its part
// of the request body, and reserved, what it holds of the job's memory.
type itemCost struct {
	size, reserved int64
}

// shardState is the bulk client's view of one shard: the buffer being filled, how many
// buffers are waiting or out, and how large its buffers should be.
type shardState struct {
	key shardKey
	// levelNode is the node whose levels hold this shard's, nil until it has one.
	levelNode *nodeState
	// ordered is false for the buffers of documents that belong to no shard, which
	// have no order to keep and may have several requests out at once.
	ordered bool
	open    *buffer
	// pending counts the shard's buffers that are sealed and not complete, and
	// inflight those whose request is out. An ordered shard has at most one out.
	pending, inflight int
	// controller decides how large the shard's buffers are. It is fed the time the
	// shard's own requests took, which is why a request carries one shard.
	controller *shardController
	// idleSince is when the shard last had something buffered or in flight.
	idleSince time.Time
	// skipped marks the shard as passed over in the current dispatch pass.
	skipped uint64
}

// blocked reports whether a buffer sealed now would have to wait for an earlier
// one of the same shard.
func (ss *shardState) blocked() bool {
	return ss.ordered && ss.pending > 0
}

// hasBlockedReqs reports whether the shard has a request in flight and more of its
// documents waiting behind it: an open buffer, or a sealed buffer not yet sent. A
// shard without ordering sends its buffers side by side, so none of them waits.
func (ss *shardState) hasBlockedReqs() bool {
	return ss.ordered && ss.inflight > 0 && (ss.open != nil || ss.pending > ss.inflight)
}

// trackBlocked keeps the BlockedShards gauge, the number of shards for which
// hasBlockedReqs holds. GetStats reads the gauge without the scheduler's lock, so it
// is adjusted as shards change rather than counted from them. Every change to a
// shard that can change hasBlockedReqs calls trackBlocked with the value
// hasBlockedReqs had before the change: when a shard opens a buffer, sends one, or
// has one answered. Sealing is not among them: it moves a waiting buffer from open
// to sealed, and hasBlockedReqs keeps its value. It must be called with the
// scheduler's lock held.
func (s *scheduler) trackBlocked(ss *shardState, before bool) {
	after := ss.hasBlockedReqs()
	switch {
	case after == before:
	case after:
		s.bi.stats.blockedShards.Add(1)
	default:
		s.bi.stats.blockedShards.Add(-1)
	}
}

// trackQueued keeps the QueuedBuffers statistic: the sealed buffers not yet sent.
// It must be called with the scheduler's lock held, after s.sealed changes.
func (s *scheduler) trackQueued() {
	var queued int
	for _, b := range s.sealed {
		if !b.dispatched {
			queued++
		}
	}
	s.bi.stats.queuedBuffers.Store(int64(queued))
}

// nodeState is the bulk client's view of one node: what is buffered for it and what is
// out to it, and how many bytes it may have out.
type nodeState struct {
	name string
	node Node
	// opens are the node's open buffers.
	opens map[*buffer]struct{}
	// held is everything held for the node, in bytes: open buffers, sealed
	// buffers waiting, and requests out.
	held atomic.Int64
	// hold is the congestion window on held; see holdWindow.
	hold *holdWindow
	// room, when not nil, is closed when held falls, to wake the Adds waiting for
	// the node to hold less.
	room chan struct{}
	// queued counts the node's sealed buffers not yet sent, and inflight its
	// requests out. flightBytes is the size of those requests, which windowBytes
	// bounds.
	queued, inflight int
	flightBytes      int64
	// serverShare is the smoothed share of a request's time that it spends at the
	// node, from the took of its responses: 1 when the wire costs nothing, and less
	// the longer requests spend on it, and no less than minServerShare; 0 until a
	// response has given it a value. See nodeReqLimit.
	serverShare float64
	// bufferFrac and slowdown are smoothed readings of the node for the statistics:
	// the size of its shards' buffers as a fraction of the most they get, and how much
	// longer than expected the node takes for its requests. Guarded by the
	// scheduler's lock.
	bufferFrac, slowdown float64
	// levels holds the smoothed level of each shard the node serves: its flushes'
	// time over what they would need. A shard is measured against the others'.
	// Guarded by the scheduler's lock.
	levels map[*shardState]float64
	// windowBytes is how many bytes may be out to the node at once. It starts wide
	// open and is shrunk by a 429; see sched.Window.
	windowBytes *sched.Window
	// nodeWriteSaturated is set when the target node is write-saturated as its
	// previous flush ends. complete pins windowBytes' size only when the node becomes
	// write-saturated (i.e. when the new flushResult's nodeWriteSaturated is set and
	// this field is not). Guarded by the scheduler's lock.
	nodeWriteSaturated bool
	// rate keeps the best service rate the node has shown, which seeds the shards that
	// start on it.
	rate rateTracker
	// sink serves documents that belong to no shard.
	sink *shardState
	// windowHeld is the pump pass in which a sealed buffer for the node was held
	// back by the node itself, its byte window or its request limit, and not by
	// NumWorkers. The node takes nothing else in that pass, and
	// sealFullest seals nothing for it until a later pass finds it free; see mayGo.
	windowHeld uint64
	// stats holds the node's statistics as atomics, for GetTargetStats to read.
	stats nodeAtomicStats
}

// windowReqs is how many requests the node's write pool has room for, as the
// transport tracks it: the pool's window, 1 while the node is reported refusing
// writes, and 0 when the transport reports none. It chooses the node for documents
// that belong to no shard and does not cap requests. The transport updates it once
// per node statistics poll, keeps it at or below the pool's thread count, and
// halves it when the pool's queue reaches half its capacity or grows by more than
// the pool's thread count between polls.
//
// The window caps nothing for shard buffers: nodeReqLimit caps the requests to a
// node, from the pool's configured size.
func (ns *nodeState) windowReqs() int {
	p := ns.node.pool()
	if p.Overloaded {
		return 1
	}

	return max(p.Window, 0)
}

// peerLevel is what the shard is measured against: the mean level of the node's
// other shards, so that a slowdown the whole node shares reads as none for any of
// them. A shard alone on its node, the sink of documents that belong to no shard
// among them, is measured against itself, and so keeps its size until the node
// rejects. It is 0 when there is nothing to measure against yet.
func (ns *nodeState) peerLevel(ss *shardState) float64 {
	var sum float64
	others := 0
	for other, level := range ns.levels {
		if other != ss {
			sum += level
			others++
		}
	}
	if others == 0 {
		return ss.controller.normS
	}

	return sum / float64(others)
}

// overloaded reports whether the node is overloaded or still recovering from it: the
// transport reports it refusing writes, or a 429 has shrunk windowBytes and it has not
// grown back. A shard that starts on an overloaded node climbs to full size instead of
// starting there.
func (ns *nodeState) overloaded() bool {
	return ns.node.writeSaturated() || ns.windowBytes.SizeRatio() < 1
}

// windowHasReqCap reports whether the node's write pool has room for one more
// request; see windowReqs. A node the transport reports no window for always has.
func (ns *nodeState) windowHasReqCap() bool {
	n := ns.windowReqs()

	return n == 0 || ns.inflight+ns.queued < n
}

// scheduler owns every buffer from the moment its first document is added to the
// moment its request completes. One lock guards it; the work done under the lock is
// bookkeeping, and serializing and sending a buffer happen outside it.
//
// Three limits keep memory and load bounded, each acting on a different level:
//
//   - the job's memory, a hard limit: when it is spent Add waits, and the fullest
//     buffer is sent at once so that waiting does not last;
//   - a node's window, which a 429 shrinks: the bytes that may be out to the node at
//     once. A sealed buffer that would take the node past it waits, and still counts
//     against the job's memory;
//   - a shard's buffer, which follows how fast the shard is served: a buffer that
//     reaches it is sealed and sent.
//
// Ordering. The server applies the documents of one request to a shard in order,
// but applies two requests in whatever order they arrive, and nothing else orders
// them: not the node they were sent to, and not the order they were sent in. So a
// shard has one request outstanding at a time. The documents that arrive meanwhile
// gather in its next buffer, which grows past its usual size to the ceiling instead
// of queueing small ones, and a shard that moves to another node changes only where
// its next buffer is sent. The same rule keeps a hot shard from taking over a node.
type scheduler struct {
	sync.Mutex

	bi *bulkClient

	shards map[shardKey]*shardState
	nodes  map[string]*nodeState
	// nodeList is every node in nodes, in the order they were first used, for
	// GetTargetStats to read without the lock.
	nodeList atomic.Pointer[[]*nodeState]

	// work is the workspace publishLoad and pump reuse.
	work loadWork
	// roomWaits counts the nodes an Add is waiting on to hold less; see waitRoom.
	roomWaits int
	// maxRequest is the largest request the nodes have been found to accept, learned
	// from a 413, or 0 while none has refused one. Never raised: it is a setting of
	// the cluster and not a load.
	maxRequest int64
	// sealed are the buffers waiting to be sent, in the order they were sealed.
	sealed []*buffer
	// live holds every buffer that is not complete.
	live map[*buffer]struct{}
	// lastByID maps the order key of a document that belongs to no shard to the
	// buffer it was last added to, for as long as that buffer has not finished.
	lastByID map[orderKey]*buffer
	// draining holds the indexes whose buffers a placementChanged is waiting out,
	// from sealIndex until it has recorded the new placement. Each channel is closed
	// by endDrain, when the index's shards have quiesced.
	draining map[string]chan struct{}
	// sealedPending counts buffers that are sealed and not complete.
	sealedPending int
	// inflight counts the requests out to every node, which NumWorkers caps.
	inflight int
	// routerNodes is how many nodes the router last listed for writes, which
	// tells hasWorker whether there are other nodes to leave a request for, before
	// the bulk client has sent to them and after one has left the cluster.
	routerNodes int
	// sink is the node unrouted documents are being filled into.
	sink *nodeState
	pass uint64

	closed, stopped bool
}

func newScheduler(bi *bulkClient) *scheduler {
	return &scheduler{
		bi:     bi,
		shards: make(map[shardKey]*shardState),
		nodes:  make(map[string]*nodeState),
		live:   make(map[*buffer]struct{}),

		lastByID: make(map[orderKey]*buffer),
		draining: make(map[string]chan struct{}),
	}
}

// nodeFor returns the state for the node, creating it on first use.
func (s *scheduler) nodeFor(node Node) *nodeState {
	if ns, ok := s.nodes[node.Name]; ok {
		// The transport may hand out a fresh connection object for a node that came
		// back; keep the view of it current for the buffers started from now on.
		ns.node = node

		return ns
	}

	ns := &nodeState{
		name:        node.Name,
		node:        node,
		opens:       make(map[*buffer]struct{}),
		windowBytes: sched.NewWindow(s.bi.window),
		hold:        s.newHold(),
		rate:        rateTracker{floor: float64(s.bi.config.FlushBytes) * sizingMinSampleFraction},

		bufferFrac: s.bi.sizing.start() / s.bi.sizing.max,
	}
	ns.sink = &shardState{key: unplacedKey(), controller: newShardController(s.bi.sizing), idleSince: s.bi.now()}
	s.nodes[node.Name] = ns
	ns.storeStats()
	s.addNode(ns)
	s.countRouterNodes()

	return ns
}

// shardFor returns the state for the shard, creating it on first use.
func (s *scheduler) shardFor(key shardKey) *shardState {
	if ss, ok := s.shards[key]; ok {
		return ss
	}

	ss := &shardState{key: key, ordered: true, controller: newShardController(s.bi.sizing), idleSince: s.bi.now()}
	s.shards[key] = ss

	return ss
}

// sinkNode picks the node for documents that belong to no shard: it keeps filling
// the buffer it has, and starts the next on the nearest node with room, moving on
// to the next nearest only when the nearest's write pool, as the transport reports
// it, has no room; see windowHasReqCap. That sends a stream of unrouted documents in large buffers to as few
// nodes as will take them, which leaves the server the most work to do per request.
func (s *scheduler) sinkNode() *nodeState {
	if s.sink != nil && s.sink.sink.open != nil {
		return s.sink
	}

	nodes := s.bi.router.WriteNodes()
	if len(nodes) == 0 {
		s.sink = s.nodeFor(Node{})

		return s.sink
	}

	best := s.nodeFor(nodes[0])
	for _, n := range nodes {
		ns := s.nodeFor(n)
		if ns.windowHasReqCap() {
			best = ns

			break
		}
		if ns.inflight+ns.queued < best.inflight+best.queued {
			best = ns
		}
	}

	s.sink = best

	return best
}

// add places an item in shard ss on node ns, as target returned them. order
// names the documents written in the order they were added; see orderKey.
// reserved is what the item holds of the job's memory, and size the estimated
// size of its part of the request body.
//
// It must be called with the lock held, and with the lock held since target.
func (s *scheduler) add(item BulkIndexerItem, size, reserved int64, ss *shardState, ns *nodeState, order orderKey) {
	s.bi.stats.itemBytes.Add(nonNegative(item.bodyBytes))
	storeMax(&s.bi.stats.maxItemBytes, nonNegative(item.bodyBytes))

	s.enqueue(item, itemCost{size: size, reserved: reserved}, ss, ns, order)
}

// target returns the shard and the node an item placed in key on node is queued
// for. key is nil for an item that belongs to no shard. It must be called with
// the lock held.
func (s *scheduler) target(key *shardKey, node Node) (*shardState, *nodeState) {
	var ss *shardState
	var ns *nodeState

	if key != nil {
		ss = s.shardFor(*key)
		if node.Name != "" {
			ns = s.nodeFor(node)
		}
	}

	if ss != nil && ss.open != nil {
		ns = ss.open.node
	} else {
		if ns == nil {
			ns = s.sinkNode()
		}
		if ss == nil {
			ss = ns.sink
		}
	}

	return ss, ns
}

// newHold returns a node's hold window. It starts at MaxMemoryBytes, until
// nodeAdmits gives it its initial window, and is kept between two full buffers
// and that; with TargetFixed it stays at MaxMemoryBytes.
func (s *scheduler) newHold() *holdWindow {
	ceiling := int64(s.bi.config.MaxMemoryBytes)
	buffer := int64(s.bi.config.FlushBytes)
	if s.bi.sizing.targetFixed {
		return newHoldWindow(ceiling, ceiling)
	}

	return newHoldWindow(buffer, ceiling)
}

// nodeAdmits reports whether an item of n bytes for shard ss may be held for its
// node ns now: the node's hold window admits it, or the shard has no sealed buffer
// waiting to be sent, so that every shard may go on filling a buffer while its
// request is out, whatever the others on its node hold. A shard with a buffer
// waiting is queueing in the bulk client, which is what the window bounds. It must
// be called with the lock held.
func (s *scheduler) nodeAdmits(ss *shardState, ns *nodeState, n int64) bool {
	if !ns.hold.started {
		ns.hold.start(initialHoldBuffers * int64(ns.nodeReqLimit()) * int64(s.bi.config.FlushBytes))
	}

	return ss.pending == ss.inflight || ns.hold.admits(ns.held.Load(), n)
}

// initialHoldBuffers is the hold window a node starts with, in full buffers for
// each request the node may have out: one out and one filling behind it. A node
// whose write pool size is not known has no request limit, and its window stays
// at MaxMemoryBytes until a signal reduces it.
const initialHoldBuffers = 2

// waitRoom returns a channel closed when ns next holds less, for an Add that the
// node's hold window does not admit. Memory comes back as requests finish, so the
// fullest of the node's open buffers is sealed now if the node can be sent it,
// in place of waiting for a size or an interval that may be far off. It must be
// called with the lock held.
func (s *scheduler) waitRoom(ns *nodeState) <-chan struct{} {
	if ns.room == nil {
		ns.room = make(chan struct{})
		s.roomWaits++
	}
	s.sealFullestOn(ns)

	return ns.room
}

// relieveWaitingNodes seals, for each node an Add waits on, the fullest open buffer
// the node can be sent now; see waitRoom. It runs as each request completes, which
// is when a node has room again. It must be called with the lock held.
func (s *scheduler) relieveWaitingNodes() {
	if s.roomWaits == 0 {
		return
	}
	for _, ns := range s.nodes {
		if ns.room != nil {
			s.sealFullestOn(ns)
		}
	}
}

// sealFullestOn seals the fullest open buffer of ns that the node can be sent now,
// when nothing sealed for it is waiting already. It must be called with the lock
// held.
func (s *scheduler) sealFullestOn(ns *nodeState) {
	if ns.queued > 0 {
		return
	}
	var fullest *buffer
	for b := range ns.opens {
		if b.shard.blocked() || !b.ready() || !s.nodeHasRoom(ns, b.bytes) {
			continue
		}
		if fullest == nil || b.bytes > fullest.bytes {
			fullest = b
		}
	}
	if fullest != nil {
		s.seal(fullest, flushPressure, s.bi.config.Context)
	}
}

// enqueue puts an item in a buffer of shard ss on node ns: the shard's open
// buffer, or for a document that belongs to no shard and must follow an earlier
// one that has not finished, the buffer that holds such documents. It must be
// called with the lock held.
func (s *scheduler) enqueue(item BulkIndexerItem, cost itemCost, ss *shardState, ns *nodeState, order orderKey) {
	keyed := !ss.ordered && order.ordered()

	var b *buffer
	if keyed {
		b = s.followerFor(ss, order)
	}

	blockedBefore := ss.hasBlockedReqs()
	if b == nil {
		b = ss.open
		if b == nil {
			ss.controller.begin(ns.overloaded())
			b = &buffer{shard: ss, node: ns, items: s.bi.getItems(), done: make(chan struct{})}
			ss.open = b
			ns.opens[b] = struct{}{}
			s.live[b] = struct{}{}
		}
	}

	b.items = append(b.items, item)
	if b.follows != nil {
		b.costs = append(b.costs, cost)
	}
	s.trackBlocked(ss, blockedBefore)
	if keyed {
		s.lastByID[order] = b
	}
	b.bytes += cost.size
	b.held += cost.reserved
	s.hold(b.node, cost.reserved)
	ss.idleSince = s.bi.now()

	s.sealIfFull(b)
}

// followerFor returns the buffer a document that belongs to no shard must go to
// so that it reaches the server after the earlier document with its order key, or
// nil when it may join the open buffer ss: there is no such document unfinished,
// or it is in that buffer already.
//
// A shard's buffers go one at a time, but these may be out together, and two
// requests that carry the same document could then reach the server in either
// order. So a document whose key is in a buffer that has not finished is held in
// a buffer of its own that follows that one, and only it waits: the documents
// added with it go on filling the open buffer and are sent at its size. When the
// earlier buffer finishes, the held documents join the buffer being filled; see
// rejoin. Buffers are filled one after another, so a buffer only ever follows an
// earlier one and the waits cannot form a cycle. A stream whose keys do not repeat
// within a buffer's lifetime never holds a document.
func (s *scheduler) followerFor(ss *shardState, order orderKey) *buffer {
	prev := s.lastByID[order]
	if prev == nil || prev == ss.open {
		return nil
	}

	// prev holds documents that wait already, and is still taking more.
	if prev.follows != nil && !prev.sealed {
		return prev
	}

	if f := prev.follower; f != nil && !f.sealed {
		return f
	}

	// A follower that was sealed is sent after prev as it is; the documents that
	// follow prev from now on gather in a new one.
	f := &buffer{shard: prev.shard, node: prev.node, follows: prev, items: s.bi.getItems(), done: make(chan struct{})}
	prev.follower = f
	f.node.opens[f] = struct{}{}
	s.live[f] = struct{}{}

	return f
}

// rejoin moves the documents of f, a buffer that followed one that has now
// finished, into the buffer being filled for documents that belong to no shard, so
// that they go out in a request of full size and not in one of their own. Each is
// queued as Add queues it, so a document whose key is in a buffer that has not
// finished yet waits again. It must be called with the lock held.
func (s *scheduler) rejoin(f *buffer) {
	delete(f.node.opens, f)
	delete(s.live, f)
	s.release(f.node, f.held)

	items, costs := f.items, f.costs
	for _, item := range items {
		if order := s.bi.orderKeyFor(item); s.lastByID[order] == f {
			delete(s.lastByID, order)
		}
	}

	for i, item := range items {
		ns := s.sinkNode()
		s.enqueue(item, costs[i], ns.sink, ns, s.bi.orderKeyFor(item))
	}

	f.items, f.costs = nil, nil
	s.bi.putItems(items)
}

// ready reports whether the buffer b follows, if any, has finished.
func (b *buffer) ready() bool {
	return b.follows == nil || b.follows.finished
}

// hold records that n more bytes are held for the node, in an open buffer.
func (s *scheduler) hold(ns *nodeState, n int64) {
	ns.held.Add(n)
}

// release records that a buffer's n bytes are no longer held for the node.
func (s *scheduler) release(ns *nodeState, n int64) {
	ns.held.Add(-n)
	if ns.room != nil && n > 0 {
		close(ns.room)
		ns.room = nil
		s.roomWaits--
	}
}

// sealIfFull seals an open buffer that has reached the size chosen for its shard.
// A buffer that has to wait for an earlier buffer of its shard keeps collecting
// documents, up to the largest size a shard is ever sent, since sealing it would
// only queue it: this is how a hot shard, which has one request outstanding at a
// time, ends up sending fewer, larger requests instead of a queue of small ones.
func (s *scheduler) sealIfFull(b *buffer) {
	if b.sealed {
		return
	}

	sz := b.shard.controller

	switch {
	case b.bytes >= s.capped(sz.ceiling()):
		s.seal(b, flushSize, s.bi.config.Context)
	case b.bytes >= s.capped(sz.bytes()) && !b.shard.blocked():
		s.seal(b, flushSize, s.bi.config.Context)
	}
}

// seal closes a buffer to further documents and queues it to be sent, to run its
// request on ctx.
func (s *scheduler) seal(b *buffer, trigger flushTrigger, ctx context.Context) {
	if b.sealed {
		return
	}

	b.sealed = true
	b.sealedAt = s.bi.now()
	b.ctx = ctx

	ss, ns := b.shard, b.node
	if ss.open == b {
		ss.open = nil
	}
	delete(ns.opens, b)
	ns.queued++
	ns.storeStats()
	ss.pending++
	s.sealed = append(s.sealed, b)
	s.sealedPending++
	s.trackQueued()

	switch trigger {
	case flushSize:
		s.bi.stats.numByteFlushes.Add(1)
	case flushInterval:
		s.bi.stats.numTimerFlushes.Add(1)
	case flushPressure:
		s.bi.stats.numPressureFlushes.Add(1)
	case flushClose:
		s.bi.stats.numCloseFlushes.Add(1)
	case flushRequested:
	}

	s.pump()
}

// nodeHasRoom reports whether the node can take one more request of size bytes now:
// NumWorkers leaves room for it (see hasWorker), the node has fewer requests out
// than its write threads can work through (see nodeReqLimit), and its byte window
// has room for it. pump sends a buffer only when it holds, and sealFullest seals
// one early only when it holds, so that a buffer sealed for memory goes out at
// once.
func (s *scheduler) nodeHasRoom(ns *nodeState, bytes int64) bool {
	if n := ns.nodeReqLimit(); n > 0 && ns.inflight >= n {
		return false
	}

	return s.hasWorker(ns) && ns.windowBytes.CanWrite(ns.flightBytes, bytes)
}

// nodeReqsPerWriteThread is how many requests a node may have out for each thread
// of its write pool: one at work on each thread and one waiting behind it, so that
// a thread that finishes finds its next request already there.
const nodeReqsPerWriteThread = 2

// nodeReqLimit is the most requests the node may have out at once, or 0, no
// limit, until the node reports its write pool's size. It keeps
// nodeReqsPerWriteThread requests at the node for each thread of the pool. A
// request past what the threads and the one waiting behind each can take only
// waits in the node's queue, adding to every request's latency and nothing to
// throughput, and once the queue is full the node refuses it with a 429.
//
// A request out is not at the node for all of its time: it is also on the wire,
// to the node and back. By Little's law the requests at the node are the requests
// out times the share of their time they spend there, serverShare, so the limit
// on requests out is the limit at the node over that share. With no time on the
// wire it is nodeReqsPerWriteThread for each thread; on a link whose round trip is
// as long as the node's work it is twice that. A node whose share is not known
// yet is held to the limit at the node.
//
// The limit follows the node's configured threads, not the transport's window,
// which moves once per statistics poll and halves whenever the queue fills.
func (ns *nodeState) nodeReqLimit() int {
	threads := max(ns.node.pool().MaxWindow, 0)
	if threads == 0 {
		return 0
	}
	atNode := float64(nodeReqsPerWriteThread * threads)
	if ns.serverShare <= 0 {
		return int(atNode)
	}

	return int(math.Ceil(atNode / ns.serverShare))
}

// minServerShare is the smallest share of a request's time at the node that
// learnServerShare records, so that a took the node rounds down to 0, or a link far
// slower than the node, does not take the limit off altogether: the limit is at
// most 1/minServerShare times what it is with nothing on the wire.
const minServerShare = 1.0 / 16

// feedHold tells the node's hold window how the request of buffer b ended, and
// counts a reduction by its cause: a 429, or for a request the node accepted, a
// sojourn in the bulk client longer than a request to the node takes. A request
// that failed for another reason, or indexed nothing, says neither. It must be
// called with the scheduler's lock held, before the buffer's bytes are released.
func (ns *nodeState) feedHold(b *buffer, result flushResult) {
	switch {
	case result.rejected:
		if ns.hold.rejected(ns.holdLoad()) {
			ns.stats.holdReductions[HoldReductionRejected].Add(1)
		}
	case result.hasValidLatency():
		if ns.hold.ack(b.bytes, result.latency, b.queued, ns.holdLoad()) {
			ns.stats.holdReductions[HoldReductionSojourn].Add(1)
		}
	}
}

// holdLoad returns what the bulk client holds for the node now. It must be called
// with the scheduler's lock held.
func (ns *nodeState) holdLoad() holdLoad {
	return holdLoad{held: ns.held.Load(), flight: ns.flightBytes}
}

// learnServerShare folds the share of the flush's time that it spent at the node
// into serverShare, floored at minServerShare. A flush with no took to read leaves
// it as it was.
func (ns *nodeState) learnServerShare(f flushResult) {
	if f.tookLatency <= 0 {
		return
	}
	share := math.Max(minServerShare, math.Min(float64(f.took)/float64(f.tookLatency), 1))
	if ns.serverShare <= 0 {
		ns.serverShare = share

		return
	}
	ns.serverShare = smooth(ns.serverShare, share)
}

// hasWorker reports whether NumWorkers leaves room for one more request to ns.
// NumWorkers caps the requests out to every node together, and while the bulk
// client knows more than one node, no one node may take all of them: one slot is
// always left to the others, so a node that stops answering does not stop them.
// Without NumWorkers there is no cap across nodes.
func (s *scheduler) hasWorker(ns *nodeState) bool {
	limit := s.bi.config.NumWorkers
	if limit <= 0 {
		return true
	}
	if s.inflight >= limit {
		return false
	}

	nodes := s.routerNodes
	if nodes == 0 {
		// A router that lists no nodes for writes still places documents on them.
		nodes = len(s.nodes)
	}

	return nodes < 2 || limit < 2 || ns.inflight < limit-1
}

// countRouterNodes records how many nodes the router lists for writes. It runs
// when a node is first seen and on every periodic flush, which is often enough for
// a count that changes only as the cluster does. It must be called with the lock
// held.
func (s *scheduler) countRouterNodes() {
	s.routerNodes = len(s.bi.router.WriteNodes())
}

// sealFullest seals the fullest open buffer that can go out at once: its shard has
// no earlier buffer unfinished, it does not hold documents that wait for an earlier
// buffer with their key (see followerFor), its node has room for it (see
// nodeHasRoom), and no buffer queued for the node waits for its byte window (see
// mayGo). The shard's test is stricter than pump's, which only waits for an
// earlier request to be out. Sealing a buffer
// that cannot go out frees nothing, because it only queues until the requests ahead
// of it are answered, and it splits the batch it was becoming into small requests.
// When one of those requests is answered, complete looks again.
//
// The node's room counts only requests out, not buffers queued for the node, and
// so it is right only once pump has sent every queued buffer that can go: a slot a
// queued buffer can take is not free. Every seal pumps, and complete pumps before it
// calls this. Buffers queued behind their own shard's request, or behind an earlier
// buffer with one of their ids, do not count against the node's room, since they are
// not going out either: counting them would let one stalled shard's queue keep every
// other shard's buffers open.
func (s *scheduler) sealFullest() {
	var fullest *buffer

	for _, n := range s.nodes {
		if n.windowHeld != 0 && n.windowHeld == s.pass {
			// A buffer queued for the node waits for its byte window; a smaller one
			// sealed now would go out in the room it waits for.
			continue
		}
		for b := range n.opens {
			if b.shard.blocked() || !b.ready() || !s.nodeHasRoom(n, b.bytes) {
				continue
			}
			if fullest == nil || b.bytes > fullest.bytes {
				fullest = b
			}
		}
	}

	if fullest != nil {
		s.seal(fullest, flushPressure, s.bi.config.Context)
	}
}

// sealAllOpen seals every open buffer.
func (s *scheduler) sealAllOpen(trigger flushTrigger, ctx context.Context) {
	for _, ns := range s.nodes {
		for b := range ns.opens {
			s.seal(b, trigger, ctx)
		}
	}
}

// pump sends every sealed buffer that may go: those whose node has room and whose
// shard has no request out. A buffer that has to wait does not hold up the ones
// behind it, except for later buffers of its own shard, which must not overtake it.
//
// Without NumWorkers nothing is short but the nodes' own room, so one pass over the
// queue sends all it can; see pumpPass. With NumWorkers the requests are handed out
// a round at a time, so that the nodes share the workers; see pumpRound.
func (s *scheduler) pump() {
	if s.stopped || len(s.sealed) == 0 {
		return
	}

	if s.bi.config.NumWorkers <= 0 {
		s.pumpPass()
	} else {
		for s.pumpRound() {
		}
	}
	s.trackQueued()
}

// pumpPass sends, in the order they were sealed, every sealed buffer that may go,
// and keeps the others queued in that order. It must be called with the lock held.
func (s *scheduler) pumpPass() {
	s.pass++
	remaining := s.sealed[:0]
	for _, b := range s.sealed {
		if !s.mayGo(b) {
			remaining = append(remaining, b)

			continue
		}
		s.dispatch(b)
	}
	clear(s.sealed[len(remaining):])
	s.sealed = remaining
}

// mayGo reports whether sealed buffer b may be sent now, in pass s.pass: its shard
// has no request out and no earlier buffer passed over in this pass, its node has
// room and is not held, and it follows no buffer that has not finished. A buffer
// passed over for its shard or its node marks the shard, so that the shard's later
// buffers keep their place behind it. It must be called with the lock held.
//
// A buffer that may go but for its node's byte window holds the node: the node's
// later buffers wait behind it in this pass, however small. Without that, smaller
// buffers would go out in the room it waits for, and while they kept coming the
// node would never have room enough for it. Held, the node's requests out are
// answered, and it goes when it fits or when nothing else is out.
func (s *scheduler) mayGo(b *buffer) bool {
	ss, ns := b.shard, b.node
	if ss.skipped == s.pass || (ss.ordered && ss.inflight > 0) || ns.windowHeld == s.pass {
		ss.skipped = s.pass

		return false
	}

	// Waiting for an earlier buffer does not hold up the buffers behind it,
	// which do not share its documents unless they follow it in turn.
	if !b.ready() {
		return false
	}

	if !s.nodeHasRoom(ns, b.bytes) {
		ss.skipped = s.pass
		if s.hasWorker(ns) {
			ns.windowHeld = s.pass
		}

		return false
	}

	return true
}

// pumpRound sends at most one buffer to each node, the oldest that may go, the
// nodes with the fewest requests out first, and reports whether it sent any. When
// NumWorkers is short of what the queue could use, rounds have the nodes share it
// instead of the first buffers sealed taking it all. It must be called with the
// lock held.
func (s *scheduler) pumpRound() bool {
	s.pass++

	picks := s.work.picks[:0]
	for _, b := range s.sealed {
		if !s.mayGo(b) {
			continue
		}
		// A shard's later buffers keep their place behind this one, whether it is
		// sent this round or not: one picked is not out yet, and a shard that moved
		// can have buffers queued for two nodes.
		b.shard.skipped = s.pass
		if slices.ContainsFunc(picks, func(p *buffer) bool { return p.node == b.node }) {
			// The node has its buffer for this round.
			continue
		}
		picks = append(picks, b)
	}

	slices.SortStableFunc(picks, func(a, b *buffer) int { return a.node.inflight - b.node.inflight })

	sent := false
	for _, b := range picks {
		if !s.nodeHasRoom(b.node, b.bytes) {
			continue
		}
		s.dispatch(b)
		sent = true
	}
	clear(picks)
	s.work.picks = picks[:0]

	if sent {
		s.sealed = slices.DeleteFunc(s.sealed, func(b *buffer) bool { return b.dispatched })
	}

	return sent
}

// dispatch sends a sealed buffer. It must be called with the lock held.
func (s *scheduler) dispatch(b *buffer) {
	ss, ns := b.shard, b.node

	b.follows, b.costs = nil, nil

	blockedBefore := ss.hasBlockedReqs()
	ns.queued--
	ns.inflight++
	s.inflight++
	ns.flightBytes += b.bytes
	ns.storeStats()
	b.reductionsAtSend = ns.windowBytes.NumReductions()
	ss.inflight++
	b.dispatched = true
	b.queued = s.bi.now().Sub(b.sealedAt)
	sojourn := nonNegative(b.queued)
	ns.stats.requests.Add(1)
	ns.stats.sojournNanos.Add(sojourn)
	s.bi.stats.sojournNanos.Add(sojourn)
	b.dest = ns.node
	s.bi.flushingBytes.Add(b.held)
	s.bi.stats.inFlightRequests.Add(1)
	s.trackBlocked(ss, blockedBefore)
	s.trackQueued()

	s.bi.wg.Add(1)
	go s.bi.run(b)
}

// complete records that a buffer's request has finished, gives back its memory,
// teaches the shard and the node what the request showed, and sends whatever that
// unblocks. The error is delivered to the Flush calls waiting for the buffer, or to
// OnUnhandledError when there are none.
func (s *scheduler) complete(b *buffer, result flushResult, err error) {
	s.Lock()

	ss, ns := b.shard, b.node
	blockedBefore := ss.hasBlockedReqs()
	ss.inflight--
	ss.pending--
	ns.inflight--
	s.bi.stats.inFlightRequests.Add(-1)
	s.trackBlocked(ss, blockedBefore)

	// Two controllers, each told what it can use. The node's byte window is told only
	// whether the node rejected the request, which is the one thing a 429 says: it is
	// shrink from the bytes that were out to the node when the rejection arrived, the
	// rejected request's among them. The shard's controller is told how long the
	// request took, but not for a request the node rejected, which was answered quickly
	// because no work was done and would read as a fast flush, and not for one that
	// carries no 429 but failed, which only shrinks the buffer.
	//
	// When nodeWriteSaturated changes from false to true, the byte window is pinned for
	// pinFlushes results, as after a shrink, but not shrunk. While nodeWriteSaturated
	// stays true the window grows as usual: the transport keeps it set until a node
	// statistics poll finds no new refusals, which can be the whole time other clients
	// are being refused, and a shrunken window would not grow back.
	if result.nodeWriteSaturated && !ns.nodeWriteSaturated {
		ns.windowBytes.Pin()
	}
	ns.nodeWriteSaturated = result.nodeWriteSaturated
	if result.rejected {
		ns.windowBytes.Shrink(ns.flightBytes, b.reductionsAtSend)
		ns.stats.rejections.Add(1)
	} else {
		ns.windowBytes.Grow(b.bytes)
	}
	ns.feedHold(b, result)
	ns.flightBytes -= b.bytes
	ns.learnServerShare(result)

	// A shard's first flush is measured against the best the node has shown, which
	// the node learns after this flush is folded in, so that a shard that starts while
	// the node is degraded does not take that for the best it can do.
	ss.controller.seed(ns.rate.base)
	ns.rate.learn(result)
	result.peer = ns.peerLevel(ss)
	if n, ok := ss.controller.observe(result); ok {
		// The node's slowdown is the one the shard controller measures: the flush's time on the
		// node over the time a request of that size should take, fixed cost included.
		ns.slowdown = smooth(ns.slowdown, math.Max(n-1, 0))
		s.recordLevel(ss, ns)
	}
	if result.tooLarge > 0 {
		s.capRequests(result.tooLarge)
	}
	ns.bufferFrac = smooth(ns.bufferFrac, ss.controller.fraction())
	ns.storeStats()
	s.publishLoad(result)
	ss.idleSince = s.bi.now()

	delete(s.live, b)
	s.sealedPending--
	b.finished = true
	if !ss.ordered {
		for _, item := range b.items {
			if order := s.bi.orderKeyFor(item); s.lastByID[order] == b {
				delete(s.lastByID, order)
			}
		}
	}
	// The documents that waited for this buffer may go now. Those not yet sealed
	// join the buffer being filled; a follower that was sealed, by a flush, is sent
	// on its own, which pump below does.
	if f := b.follower; f != nil {
		b.follower = nil
		if !f.sealed {
			s.rejoin(f)
		}
	}
	b.err = err
	reportToOnError := err != nil && b.waiters == 0 && s.bi.config.OnUnhandledError != nil
	// The request's worker is free once its callbacks have run, as NumWorkers
	// promises: with 1, callbacks run one at a time. OnUnhandledError runs after the
	// lock is let go, so a request that reports to it frees its worker after it.
	if !reportToOnError {
		s.inflight--
	}

	s.bi.flushingBytes.Add(-b.held)
	s.bi.budget.release(ss.key, b.held)
	s.release(ns, b.held)
	close(b.done)

	// The shard's next buffer, collected while this request was out, may be ready.
	if ss.open != nil {
		s.sealIfFull(ss.open)
	}

	s.useFreedSlot()

	s.Unlock()

	s.bi.putItems(b.items)
	b.items = nil

	if reportToOnError {
		s.bi.config.OnUnhandledError(b.ctx, err)

		s.Lock()
		s.inflight--
		s.useFreedSlot()
		s.Unlock()
	}
}

// useFreedSlot hands the slot and memory a finished request freed to what waits for
// them. A buffer already queued for the slot goes first, so pump runs before
// sealFullest; see sealFullest. If Add is still waiting for memory the request did
// not free enough, the next fullest buffer is sent, if a slot is still free for it,
// and so is one for each node an Add waits on. It must be called with the lock
// held.
func (s *scheduler) useFreedSlot() {
	s.pump()
	if s.bi.budget.waiting() > 0 {
		s.sealFullest()
	}
	s.relieveWaitingNodes()
}

// sealIndex seals the open buffers of index's shards, so that every document added
// for them goes out under the shard it was placed with, and returns every buffer of
// those shards that is not complete, for the caller to wait on. Each is sent in its
// shard's order, after the shard's earlier request has been answered. Buffers of
// documents that belong to no shard are not touched.
//
// It marks the index as draining until endDrain. An Add placed before the change,
// but queued only after this, is then turned back and placed again, instead of
// opening a buffer the caller does not wait for; see
// bulkIndexer.validShardPlacement. The placement lock the caller holds keeps it to
// one drain at a time.
func (s *scheduler) sealIndex(index string) []*buffer {
	s.Lock()
	defer s.Unlock()

	s.draining[index] = make(chan struct{})

	var pending []*buffer
	for b := range s.live {
		if !b.shard.ordered || b.shard.key.index != index {
			continue
		}
		pending = append(pending, b)
	}

	for _, b := range pending {
		s.seal(b, flushRequested, s.bi.config.Context)
	}

	return pending
}

// endDrain ends what sealIndex began, once the new placement of index is recorded,
// and wakes the Adds that were turned back while the index drained.
func (s *scheduler) endDrain(index string) {
	s.Lock()
	defer s.Unlock()

	if quiesced, ok := s.draining[index]; ok {
		close(quiesced)
		delete(s.draining, index)
	}
}

// relieve runs when an Add starts waiting for memory. The job's memory comes back
// as requests finish, so the fullest buffer is sent now to start one, in place of
// waiting for a size or an interval that may be far off.
func (s *scheduler) relieve() {
	s.Lock()
	defer s.Unlock()

	s.sealFullest()
}

// drain seals every open buffer, as sent for trigger, and waits for every buffer
// that exists to complete, running those not yet sent on run and waiting under wait. They are the
// same context for a caller who asks to be waited on and may end the work early, as
// Flush does; a caller who waits for work that is not only its own passes the
// bulk client's context as run, so that giving up on the wait does not fail what others
// added.
//
// With collect set it returns the errors of those buffers, joined, and they are
// not reported to OnUnhandledError: that is how Flush gives its caller the outcome. Without
// it drain only waits, and each buffer reports its own error to OnUnhandledError as it would
// had nobody waited.
//
// For flushClose it also closes the scheduler to Add, in the same step as it takes
// the buffers to wait for, so that the drain waits for every document Add took.
func (s *scheduler) drain(trigger flushTrigger, run, wait context.Context, collect bool) error {
	s.Lock()
	if trigger == flushClose {
		// Close turns every later Add away under the same lock as the buffers
		// below are taken, so that no Add opens a buffer this drain does not wait
		// for, which failStranded would fail as canceled.
		s.closed = true
	}
	s.sealAllOpen(trigger, run)

	buffers := make([]*buffer, 0, len(s.live))
	for b := range s.live {
		if collect {
			b.waiters++
		}
		if !b.dispatched {
			b.ctx = run
		}
		buffers = append(buffers, b)
	}
	s.Unlock()

	workersDone := s.bi.workersDone()
	var errs []error

	for i, b := range buffers {
		select {
		case <-wait.Done():
			s.abandon(collect, buffers[i:])
			return wait.Err()
		case <-workersDone:
			s.abandon(collect, buffers[i:])
			return s.bi.config.Context.Err()
		case <-b.done:
			if collect && b.err != nil {
				errs = append(errs, b.err)
			}
		}
	}

	return errors.Join(errs...)
}

// abandon withdraws a drain from the buffers it stopped waiting for, because its
// context ended or the workers stopped. A buffer that no Flush waits for reports
// its own error to OnUnhandledError when it completes, and one that completed since the
// drain began, while the drain was still counted, would otherwise have reported
// to nobody: Flush returned the context's error, not the buffer's.
func (s *scheduler) abandon(collect bool, buffers []*buffer) {
	if !collect {
		return
	}

	var unreported []*buffer

	s.Lock()
	for _, b := range buffers {
		b.waiters--
		if b.waiters > 0 {
			continue
		}

		select {
		case <-b.done:
			if b.err != nil {
				unreported = append(unreported, b)
			}
		default:
		}
	}
	s.Unlock()

	if s.bi.config.OnUnhandledError == nil {
		return
	}
	for _, b := range unreported {
		s.bi.config.OnUnhandledError(b.ctx, b.err)
	}
}

// recordLevel notes the shard's level on the node that served it, and drops it
// from the node it was on before, so a shard that moved is not counted where it
// no longer is. It must be called with the lock held.
func (s *scheduler) recordLevel(ss *shardState, ns *nodeState) {
	if ss.levelNode != nil && ss.levelNode != ns {
		delete(ss.levelNode.levels, ss)
	}
	if ns.levels == nil {
		ns.levels = map[*shardState]float64{}
	}
	ns.levels[ss] = ss.controller.normS
	ss.levelNode = ns
}

// evictIdle forgets the shards that have had nothing buffered and nothing in
// flight for a good while, with what was learned about them, so that a bulk client
// that moves from index to index does not keep a record of every shard it has
// ever written to.
func (s *scheduler) evictIdle() {
	s.Lock()
	defer s.Unlock()

	cutoff := s.bi.now().Add(-idleShardIntervals * s.bi.config.FlushInterval)
	for key, ss := range s.shards {
		if ss.open == nil && ss.pending == 0 && ss.idleSince.Before(cutoff) {
			delete(s.shards, key)
			if ss.levelNode != nil {
				delete(ss.levelNode.levels, ss)
			}
		}
	}
}

// stop stops sending, for when the construction context has ended.
func (s *scheduler) stop() {
	s.Lock()
	s.stopped = true
	s.Unlock()
}

// close ends the scheduler once the bulk client has drained. Close's drain has
// already turned Add away; this covers a Close whose drain did not run.
func (s *scheduler) close() {
	s.Lock()
	s.closed = true
	s.Unlock()
}

// makeFlushResult builds the result of a buffer's flush to node from what worker w
// recorded over its attempts, bytes and latency among them.
func makeFlushResult(node Node, bytes int64, latency time.Duration, w *worker) flushResult {
	f := flushResult{
		bytes:              bytes,
		latency:            latency,
		took:               w.took,
		tookLatency:        w.tookBusy,
		served:             w.served,
		rejected:           w.throttled,
		failed:             w.failed,
		tooLarge:           w.tooLarge,
		nodeWriteSaturated: node.writeSaturated(),
	}

	if node.Conn != nil {
		if rtt := node.Conn.RTTMedian(); rtt > 0 {
			f.idleRTT = rtt
		}
	}

	return f
}

// publishLoad stores what the controllers now know where a caller can read it
// without a lock: a rejection is counted, and the spread of each reading across the
// nodes is worked out again. It runs once per completed request, with the scheduler's
// lock held.
func (s *scheduler) publishLoad(result flushResult) {
	if result.rejected {
		s.bi.stats.numRejections.Add(1)
	}

	w := &s.work
	w.window, w.buffer, w.slow, w.weight = w.window[:0], w.buffer[:0], w.slow[:0], w.weight[:0]
	for _, ns := range s.nodes {
		w.window = append(w.window, ns.windowBytes.SizeRatio())
		w.buffer = append(w.buffer, ns.bufferFrac)
		w.slow = append(w.slow, ns.slowdown)
		w.weight = append(w.weight, float64(ns.held.Load()))
	}

	// summarize sorts a copy of each reading in the scratch it is given, and cannot
	// hand a grown one back, so it is sized here, where it is kept.
	w.tmp = slices.Grow(w.tmp[:0], len(w.window))

	st := s.bi.stats
	st.numNodes.Store(uint64(len(w.window)))
	st.nodeWindow.store(summarize(w.window, w.weight, w.tmp))
	st.bufferSize.store(summarize(w.buffer, w.weight, w.tmp))
	st.slowdown.store(summarize(w.slow, w.weight, w.tmp))
}

// loadWork is the workspace publishLoad and pump reuse, so that they allocate
// nothing once they have seen every node.
type loadWork struct {
	window, buffer, slow, weight, tmp []float64
	// picks are the buffers a round of pump sends.
	picks []*buffer
}

// capRequests learns from a request of refused bytes that a node refused for its size
// that no request should be larger than half of it, and no smaller than the least a
// shard's buffer gets. Guarded by the scheduler's lock.
func (s *scheduler) capRequests(refused int64) {
	floor := s.bi.sizing.min
	if s.bi.sizing.fixed {
		// A fixed size is not shrunk.
		floor = s.bi.sizing.max
	}
	limit := max(int64(float64(refused)*s.bi.sizing.backoff), int64(floor))
	if s.maxRequest == 0 || limit < s.maxRequest {
		s.maxRequest = limit
	}
}

// capped returns size, held to the largest request the nodes accept.
func (s *scheduler) capped(size int64) int64 {
	if s.maxRequest > 0 {
		return min(size, s.maxRequest)
	}

	return size
}
