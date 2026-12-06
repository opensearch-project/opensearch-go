// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

// fakeOpenSearch is a cluster of OpenSearch nodes served to the real transport
// through a round trip, keyed by the host each request is sent to. It answers what
// the transport asks a cluster for (the node list, each node's thread pools and
// statistics, cluster health, the shard placement and routing metadata of its
// indexes) and runs each bulk request on a node's write thread pool, which holds a
// thread for as long as the request costs to index, queues what it has no thread
// for, and refuses with a 429 what its queue cannot hold. Every count a node reports
// is an atomic read when the transport asks for it, so the transport's congestion
// control acts on the node as it is.
type fakeOpenSearch struct {
	// cfg, nodes, byAddr and shardMaps are set up by newFakeOpenSearch and not
	// changed after, so requests read them without a lock.
	cfg       fakeOSConfig
	nodes     []*fakeOSNode
	byAddr    map[string]*fakeOSNode
	shardMaps map[string]ShardMap

	// unknown counts the requests the fake did not serve, by method and path.
	unknown struct {
		sync.Mutex
		reqs map[string]int
	}
}

// fakeOSConfig sets up a fakeOpenSearch. The zero value of each field takes the
// default its comment gives.
type fakeOSConfig struct {
	// Nodes is the number of nodes, 1 by default.
	Nodes int
	// Processors is each node's os.allocated_processors, 8 by default.
	Processors int
	// Pools replaces the default configuration of the named thread pools, and adds
	// any others. The defaults are OpenSearch's for Processors cores: write fixed at
	// Processors threads with a queue of 10000, search resizable at 3*Processors/2+1
	// with 1000, get fixed at Processors with 1000, and management scaling from 1
	// to 5.
	Pools map[string]fakePoolConfig
	// Indices maps each index to its number of primary shards. The primaries are
	// spread over the nodes in turn: shard i on node i mod Nodes.
	Indices map[string]int

	// HeapBytes is each node's heap, 1 GiB by default. heap_used_percent is
	// HeapBasePercent, 10 by default, plus the bulk bodies the node holds as a
	// share of the heap.
	HeapBytes       int64
	HeapBasePercent int
	// InFlightLimit is the in_flight_requests breaker's limit, which bounds the
	// bulk bodies a node holds at once, HeapBytes by default; ParentLimit is the
	// parent breaker's, 95% of HeapBytes by default. A request that would take a
	// breaker over its limit trips it and is refused with a 429
	// circuit_breaking_exception.
	InFlightLimit, ParentLimit int64

	// Fixed, PerByte and Jitter are what a bulk request costs a write thread: Fixed,
	// plus PerByte for each byte of the request, plus up to Jitter more, drawn
	// uniformly.
	Fixed, PerByte, Jitter time.Duration
	// Slowdown multiplies what a bulk request costs on the node of that index, so
	// that one node can be slower than the rest. A node with no entry, or one of 0,
	// costs what the others do.
	Slowdown []float64

	// WireDelay holds each bulk response, after the node has answered, for up to
	// WireDelay, drawn uniformly, as a network whose latency varies would. It is
	// not in the response's took, which ends when the node answers.
	WireDelay time.Duration

	// RejectItems chooses how a full write queue refuses work. When false, the
	// node that receives a bulk request runs it as one task on its own write pool,
	// and a full queue refuses the whole request with an HTTP 429. When true, the
	// node splits the request by the node each item's shard is on and runs each
	// part on that node's write pool, as OpenSearch runs shard bulk requests on the
	// primaries, and a full queue refuses that part's items with a status of 429
	// each in a response of 200.
	RejectItems bool
}

// fakePoolType is a thread pool's executor type as a node reports it.
type fakePoolType string

const (
	fakePoolFixed     fakePoolType = "fixed"
	fakePoolResizable fakePoolType = "resizable"
	fakePoolScaling   fakePoolType = "scaling"
)

// fakePoolConfig is one thread pool's configuration.
type fakePoolConfig struct {
	Type fakePoolType
	// Size is the threads of a fixed or resizable pool.
	Size int
	// Queue is the queue capacity of a fixed or resizable pool, -1 for unbounded. A
	// scaling pool's queue is unbounded.
	Queue int
	// Core, Max and KeepAlive describe a scaling pool.
	Core, Max int
	KeepAlive string
	// WaitTime has a fixed pool report total_wait_time_in_nanos, as a resizable
	// pool always does.
	WaitTime bool
}

func (c *fakeOSConfig) withDefaults() fakeOSConfig {
	cfg := *c
	cfg.Nodes = max(cfg.Nodes, 1)
	if cfg.Processors <= 0 {
		cfg.Processors = 8
	}
	if cfg.HeapBytes <= 0 {
		cfg.HeapBytes = 1 << 30
	}
	if cfg.HeapBasePercent <= 0 {
		cfg.HeapBasePercent = 10
	}
	if cfg.InFlightLimit <= 0 {
		cfg.InFlightLimit = cfg.HeapBytes
	}
	if cfg.ParentLimit <= 0 {
		cfg.ParentLimit = cfg.HeapBytes * 95 / 100
	}

	procs := cfg.Processors
	pools := map[string]fakePoolConfig{
		poolNameWrite: {Type: fakePoolFixed, Size: procs, Queue: 10000},
		"search":      {Type: fakePoolResizable, Size: procs*3/2 + 1, Queue: 1000},
		"get":         {Type: fakePoolFixed, Size: procs, Queue: 1000},
		"management":  {Type: fakePoolScaling, Core: 1, Max: 5, KeepAlive: "5m"},
	}
	maps.Copy(pools, c.Pools)
	cfg.Pools = pools

	return cfg
}

// poolNameWrite is the thread pool bulk requests run on.
const poolNameWrite = "write"

// fakePool is one of a node's thread pools: threads, a bounded queue, and the
// counters OpenSearch reports for it.
type fakePool struct {
	name string
	cfg  fakePoolConfig

	// slots holds a token for each thread at work; a task that gets one runs.
	slots chan struct{}

	active, queued   atomic.Int64
	largest          atomic.Int64 // the most threads at work at once, as reported
	peakActive       atomic.Int64 // the most threads at work at once since the last reset
	peakQueue        atomic.Int64 // the longest the queue has been since the last reset
	rejected         atomic.Int64 // cumulative
	completed        atomic.Int64 // cumulative
	waitNanos        atomic.Int64 // cumulative time tasks spent queued
	busyNanos        atomic.Int64 // cumulative time threads spent at work
	threadsAllocated atomic.Int64 // threads the pool has started, fixed pools
}

func newFakePool(name string, cfg fakePoolConfig) *fakePool {
	return &fakePool{name: name, cfg: cfg, slots: make(chan struct{}, max(cfg.maxThreads(), 1))}
}

// maxThreads is the most threads the pool runs at once.
func (c fakePoolConfig) maxThreads() int {
	if c.Type == fakePoolScaling {
		return c.Max
	}

	return c.Size
}

// queueCapacity is the pool's queue capacity, -1 for unbounded.
func (c fakePoolConfig) queueCapacity() int {
	if c.Type == fakePoolScaling {
		return -1
	}

	return c.Queue
}

// reportsWaitTime is whether the pool reports total_wait_time_in_nanos.
func (c fakePoolConfig) reportsWaitTime() bool {
	return c.Type == fakePoolResizable || c.WaitTime
}

// run runs a task that keeps a thread for work, once a thread is free. It reports
// false, without running the task, when the queue is full or ctx ends while the
// task is queued.
func (p *fakePool) run(ctx context.Context, work time.Duration) bool {
	select {
	case p.slots <- struct{}{}:
	default:
		n := p.queued.Add(1)
		if capacity := p.cfg.queueCapacity(); capacity >= 0 && n > int64(capacity) {
			p.queued.Add(-1)
			p.rejected.Add(1)

			return false
		}
		raiseTo(&p.peakQueue, n)

		start := time.Now()
		select {
		case p.slots <- struct{}{}:
		case <-ctx.Done():
			p.queued.Add(-1)
			p.waitNanos.Add(int64(time.Since(start)))

			return false
		}
		p.queued.Add(-1)
		p.waitNanos.Add(int64(time.Since(start)))
	}

	n := p.active.Add(1)
	raiseTo(&p.largest, n)
	raiseTo(&p.peakActive, n)
	raiseTo(&p.threadsAllocated, n)

	start := time.Now()
	timer := time.NewTimer(work)
	select {
	case <-timer.C:
	case <-ctx.Done():
		timer.Stop()
	}
	p.busyNanos.Add(int64(time.Since(start)))

	p.active.Add(-1)
	p.completed.Add(1)
	<-p.slots

	return true
}

// threads is the pool's current thread count, as OpenSearch reports it: a fixed or
// resizable pool keeps every thread it has started, a scaling pool keeps its core
// threads and those at work.
func (p *fakePool) threads() int64 {
	if p.cfg.Type == fakePoolScaling {
		return max(int64(p.cfg.Core), p.active.Load())
	}

	return p.threadsAllocated.Load()
}

func (p *fakePool) info() map[string]any {
	if p.cfg.Type == fakePoolScaling {
		return map[string]any{
			"type": p.cfg.Type, "core": p.cfg.Core, "max": p.cfg.Max, "keep_alive": p.cfg.KeepAlive, "queue_size": -1,
		}
	}

	return map[string]any{"type": p.cfg.Type, "size": p.cfg.Size, "queue_size": p.cfg.Queue}
}

func (p *fakePool) stats() map[string]any {
	s := map[string]any{
		"threads":   p.threads(),
		"queue":     p.queued.Load(),
		"active":    p.active.Load(),
		"rejected":  p.rejected.Load(),
		"largest":   p.largest.Load(),
		"completed": p.completed.Load(),
	}
	if p.cfg.reportsWaitTime() {
		s["total_wait_time_in_nanos"] = p.waitNanos.Load()
	}

	return s
}

// fakeBreaker is a circuit breaker: an estimate of the memory something holds,
// checked against a limit.
type fakeBreaker struct {
	limit     int64
	estimated atomic.Int64
	tripped   atomic.Int64
}

// add counts n more bytes, or trips the breaker and reports false when that would
// take the estimate over the limit.
func (b *fakeBreaker) add(n int64) bool {
	for {
		cur := b.estimated.Load()
		if b.limit > 0 && cur+n > b.limit {
			b.tripped.Add(1)

			return false
		}
		if b.estimated.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (b *fakeBreaker) stats() map[string]any {
	return map[string]any{
		"limit_size_in_bytes":     b.limit,
		"limit_size":              fmt.Sprintf("%db", b.limit),
		"estimated_size_in_bytes": b.estimated.Load(),
		"estimated_size":          fmt.Sprintf("%db", b.estimated.Load()),
		"overhead":                1.0,
		"tripped":                 b.tripped.Load(),
	}
}

// fakeOSNode is one node of a fakeOpenSearch.
type fakeOSNode struct {
	c              *fakeOpenSearch
	name, id, addr string
	// index is the node's place in the cluster: it is node n<index>.
	index int
	pools map[string]*fakePool
	// inFlight and parent are the in_flight_requests and parent breakers; the
	// others never hold anything.
	inFlight, parent fakeBreaker
	idleBreakers     map[string]*fakeBreaker

	// coordinating and primary count the bulk bytes the node received from a client
	// and the bytes it indexed on its own shards (cumulative); coordinatingNow is
	// what it holds now.
	coordinating, primary, coordinatingNow atomic.Int64

	// What the node saw, for a test to compare with what the client saw.
	bulkRequests     atomic.Int64
	outstanding      atomic.Int64 // bulk requests received and not yet answered
	peakOutstanding  atomic.Int64 // since the last reset
	outstandingSum   atomic.Int64 // outstanding as each request arrived, summed
	indexedItems     atomic.Int64
	poolRejects      atomic.Int64 // requests refused with a 429 by the write queue
	breakerRejects   atomic.Int64 // requests refused with a 429 by a breaker
	itemRejects      atomic.Int64 // items refused with a 429 by the write queue
	itemRejectedReqs atomic.Int64 // requests with an item refused
	statsPolls       atomic.Int64 // node statistics requests answered
	infoPolls        atomic.Int64 // node info requests answered

	// base is what the counters read at the last reset, which truth subtracts.
	base fakeOSNodeTruth
}

// newFakeOpenSearch builds a cluster to cfg. Node i is named n<i> and listens, as
// far as the transport can tell, on 127.0.0.1:9200+i.
func newFakeOpenSearch(cfg fakeOSConfig) *fakeOpenSearch {
	cfg = cfg.withDefaults()
	c := &fakeOpenSearch{
		cfg:       cfg,
		byAddr:    map[string]*fakeOSNode{},
		shardMaps: map[string]ShardMap{},
	}
	c.unknown.reqs = map[string]int{}
	for index, shards := range cfg.Indices {
		c.shardMaps[index] = DefaultShardMap(shards)
	}

	for i := range cfg.Nodes {
		n := &fakeOSNode{
			c:     c,
			index: i,
			name:  fmt.Sprintf("n%d", i),
			id:    fmt.Sprintf("node-id-%d", i),
			addr:  fmt.Sprintf("127.0.0.1:%d", 9200+i),
			pools: map[string]*fakePool{},
			idleBreakers: map[string]*fakeBreaker{
				"request":    {limit: cfg.HeapBytes * 60 / 100},
				"fielddata":  {limit: cfg.HeapBytes * 40 / 100},
				"accounting": {limit: cfg.HeapBytes},
			},
		}
		n.inFlight.limit = cfg.InFlightLimit
		n.parent.limit = cfg.ParentLimit
		for name, p := range cfg.Pools {
			n.pools[name] = newFakePool(name, p)
		}
		c.nodes = append(c.nodes, n)
		c.byAddr[n.addr] = n
	}

	return c
}

// seed is the address a client starts from; discovery finds the other nodes.
func (c *fakeOpenSearch) seed() string {
	return "http://" + c.nodes[0].addr
}

// nodeOf returns the node shard is on.
func (c *fakeOpenSearch) nodeOf(shard int) *fakeOSNode {
	return c.nodes[shard%len(c.nodes)]
}

// fakeStatsInterval is how often a client of a fakeOpenSearch polls each node's
// statistics: often enough that the transport sees a node's write pool within a
// few requests.
const fakeStatsInterval = 50 * time.Millisecond

// client returns a client over the real transport, seeded with the first node,
// that has discovered every node, placed the shards of every index, and polls each
// node's statistics every fakeStatsInterval.
func (c *fakeOpenSearch) client(t *testing.T) *opensearchapi.Client {
	t.Helper()

	client := newBulkTestClient(t, c.roundTrip, func(cfg *opensearchapi.Config) {
		cfg.Client.Addresses = []string{c.seed()}
		cfg.Client.DiscoverNodesOnStart = new(false)
		cfg.Client.NodeStatsInterval = fakeStatsInterval
	})

	router := ClientShardRouter(client)
	require.NotNil(t, router)

	// The first lookups register each index; discovery then fetches its shard map
	// and where its shards are.
	require.Eventually(t, func() bool {
		for index, m := range c.shardMaps {
			placed := map[string]struct{}{}
			for i := 0; i < 8*m.PrimaryShards && len(placed) < min(len(c.nodes), m.PrimaryShards); i++ {
				if target, known := lookupOne(router, index, fmt.Sprint("probe-", i)); known && target.Node.Conn != nil {
					placed[target.Node.Name] = struct{}{}
				}
			}
			if len(placed) < min(len(c.nodes), m.PrimaryShards) {
				require.NoError(t, client.Client.DiscoverNodes(t.Context()))

				return false
			}
		}

		return true
	}, 10*time.Second, 10*time.Millisecond, "the transport never placed every index's shards on its nodes")

	return client
}

// roundTrip answers a request sent to the node at req.URL.Host.
func (c *fakeOpenSearch) roundTrip(req *http.Request) (*http.Response, error) {
	n, ok := c.byAddr[req.URL.Host]
	if !ok {
		return nil, fmt.Errorf("no node at %q", req.URL.Host)
	}

	path := req.URL.Path
	segs := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/" || path == "":
		return n.rootInfo()
	case segs[0] == "_nodes":
		return c.nodesAPI(n, segs[1:])
	case path == "/_cluster/health":
		return c.health()
	case segs[0] == "_cat" && len(segs) > 1 && segs[1] == "shards":
		return c.catShards(segs[2:])
	case strings.HasPrefix(path, "/_cluster/state/metadata"):
		return c.routingMetadata(segs[3:])
	case segs[len(segs)-1] == "_bulk":
		defaultIndex := ""
		if len(segs) == 2 {
			defaultIndex = segs[0]
		}
		resp, err := c.bulk(n, req, defaultIndex)
		c.wire(req.Context())

		return resp, err
	}

	c.unknown.Lock()
	c.unknown.reqs[req.Method+" "+path]++
	c.unknown.Unlock()

	return jsonResponse(http.StatusNotFound, `{"error":{"type":"fake_not_found","reason":"not served by the fake"},"status":404}`), nil
}

// unknownRequests lists the requests the fake did not serve.
func (c *fakeOpenSearch) unknownRequests() []string {
	c.unknown.Lock()
	defer c.unknown.Unlock()

	reqs := make([]string, 0, len(c.unknown.reqs))
	for r := range c.unknown.reqs {
		reqs = append(reqs, r)
	}
	slices.Sort(reqs)

	return reqs
}

func jsonOK(v any) (*http.Response, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	return jsonResponse(http.StatusOK, string(body)), nil
}

func (n *fakeOSNode) rootInfo() (*http.Response, error) {
	return jsonOK(map[string]any{
		"name":         n.name,
		"cluster_name": "fake",
		"cluster_uuid": "fake-cluster-uuid",
		"version": map[string]any{
			"distribution": "opensearch", "number": "3.0.0", "build_type": "tar",
			"minimum_wire_compatibility_version": "2.19.0", "minimum_index_compatibility_version": "2.0.0",
		},
		"tagline": "The OpenSearch Project: https://opensearch.org/",
	})
}

// nodesAPI serves /_nodes/[_local/][stats/]<metrics>: node info, or with stats
// node statistics, of every node or with _local of the one asked.
func (c *fakeOpenSearch) nodesAPI(local *fakeOSNode, segs []string) (*http.Response, error) {
	nodes := c.nodes
	if len(segs) > 0 && segs[0] == "_local" {
		nodes, segs = []*fakeOSNode{local}, segs[1:]
	}
	stats := len(segs) > 0 && segs[0] == "stats"
	if stats {
		segs = segs[1:]
	}
	metrics := map[string]struct{}{}
	if len(segs) > 0 {
		for m := range strings.SplitSeq(segs[0], ",") {
			metrics[m] = struct{}{}
		}
	}
	want := func(m string) bool {
		_, ok := metrics[m]

		return len(metrics) == 0 || ok
	}

	out := make(map[string]any, len(nodes))
	for _, n := range nodes {
		if stats {
			n.statsPolls.Add(1)
		} else {
			n.infoPolls.Add(1)
		}
		if stats {
			out[n.id] = n.nodeStats(want)
		} else {
			out[n.id] = n.nodeInfo(want)
		}
	}

	return jsonOK(map[string]any{
		"_nodes":       map[string]int{"total": len(nodes), "successful": len(nodes), "failed": 0},
		"cluster_name": "fake",
		"nodes":        out,
	})
}

func (n *fakeOSNode) nodeInfo(want func(string) bool) map[string]any {
	info := map[string]any{
		"name":              n.name,
		"transport_address": n.addr,
		"host":              "127.0.0.1",
		"ip":                "127.0.0.1",
		"version":           "3.0.0",
		"roles":             []string{"cluster_manager", "data", "ingest"},
		"attributes":        map[string]string{},
	}
	if want("http") {
		info["http"] = map[string]any{"publish_address": n.addr, "bound_address": []string{n.addr}}
	}
	if want("os") {
		procs := n.c.cfg.Processors
		info["os"] = map[string]any{"allocated_processors": procs, "available_processors": procs}
	}
	if want("thread_pool") {
		pools := make(map[string]any, len(n.pools))
		for name, p := range n.pools {
			pools[name] = p.info()
		}
		info["thread_pool"] = pools
	}

	return info
}

func (n *fakeOSNode) nodeStats(want func(string) bool) map[string]any {
	stats := map[string]any{"name": n.name, "timestamp": time.Now().UnixMilli()}
	if want("jvm") {
		heap := n.c.cfg.HeapBytes
		used := heap*int64(n.c.cfg.HeapBasePercent)/100 + n.inFlight.estimated.Load()
		stats["jvm"] = map[string]any{"mem": map[string]any{
			"heap_used_in_bytes": used, "heap_max_in_bytes": heap, "heap_used_percent": min(100*used/heap, 100),
		}}
	}
	if want("breaker") {
		breakers := map[string]any{
			"in_flight_requests": n.inFlight.stats(),
			"parent":             n.parent.stats(),
		}
		for name, b := range n.idleBreakers {
			breakers[name] = b.stats()
		}
		stats["breakers"] = breakers
	}
	if want("thread_pool") {
		pools := make(map[string]any, len(n.pools))
		for name, p := range n.pools {
			pools[name] = p.stats()
		}
		stats["thread_pool"] = pools
	}
	if want("indexing_pressure") {
		stats["indexing_pressure"] = map[string]any{"memory": map[string]any{
			"current": map[string]any{
				"coordinating_in_bytes": n.coordinatingNow.Load(), "primary_in_bytes": 0, "replica_in_bytes": 0,
			},
			"total": map[string]any{
				"coordinating_in_bytes": n.coordinating.Load(), "primary_in_bytes": n.primary.Load(), "replica_in_bytes": 0,
				"coordinating_rejections": 0, "primary_rejections": 0, "replica_rejections": 0,
			},
			"limit_in_bytes": n.c.cfg.HeapBytes / 10,
		}}
	}

	return stats
}

func (c *fakeOpenSearch) health() (*http.Response, error) {
	shards := 0
	for _, m := range c.shardMaps {
		shards += m.PrimaryShards
	}

	return jsonOK(map[string]any{
		"cluster_name": "fake", "status": "green", "timed_out": false,
		"number_of_nodes": len(c.nodes), "number_of_data_nodes": len(c.nodes),
		"discovered_cluster_manager": true,
		"active_primary_shards":      shards, "active_shards": shards,
		"relocating_shards": 0, "initializing_shards": 0, "unassigned_shards": 0,
		"active_shards_percent_as_number": 100.0,
	})
}

// catShards serves /_cat/shards[/<index>] in JSON: every primary, STARTED on its node.
func (c *fakeOpenSearch) catShards(segs []string) (*http.Response, error) {
	var rows []map[string]string
	for index, m := range c.shardMaps {
		if len(segs) > 0 && !slices.Contains(strings.Split(segs[0], ","), index) {
			continue
		}
		for shard := range m.PrimaryShards {
			rows = append(rows, map[string]string{
				"index": index, "shard": fmt.Sprint(shard), "prirep": "p", "state": "STARTED", "node": c.nodeOf(shard).name,
			})
		}
	}

	return jsonOK(rows)
}

// routingMetadata serves /_cluster/state/metadata[/<indices>].
func (c *fakeOpenSearch) routingMetadata(segs []string) (*http.Response, error) {
	indices := map[string]any{}
	for index, m := range c.shardMaps {
		if len(segs) > 0 && segs[0] != "" && !slices.Contains(strings.Split(segs[0], ","), index) {
			continue
		}
		indices[index] = map[string]any{
			"routing_num_shards": m.RoutingNumShards,
			"settings": map[string]any{"index": map[string]any{
				"number_of_shards": fmt.Sprint(m.PrimaryShards), "replication": map[string]string{"type": "DOCUMENT"},
			}},
		}
	}

	return jsonOK(map[string]any{"metadata": map[string]any{"indices": indices}})
}

// fakeBulkItem is one action of a bulk request.
type fakeBulkItem struct {
	action, index, id string
	routing           *string
	bytes             int
}

// parseFakeBulk reads the actions of a bulk request body.
func parseFakeBulk(body []byte, defaultIndex string) []fakeBulkItem {
	var items []fakeBulkItem
	lines := bytes.Split(bytes.TrimRight(body, "\n"), []byte("\n"))
	for i := 0; i < len(lines); i++ {
		var envelope map[string]bulkActionMetadata
		if json.Unmarshal(lines[i], &envelope) != nil || len(envelope) != 1 {
			continue
		}
		for action, meta := range envelope {
			item := fakeBulkItem{action: action, index: meta.Index, id: meta.DocumentID, routing: meta.Routing, bytes: len(lines[i]) + 1}
			if item.index == "" {
				item.index = defaultIndex
			}
			if action != actionDelete && i+1 < len(lines) {
				i++
				item.bytes += len(lines[i]) + 1
			}
			items = append(items, item)
		}
	}

	return items
}

// fakeOSError is an OpenSearch error object.
type fakeOSError struct {
	Type        string        `json:"type"`
	Reason      string        `json:"reason"`
	RootCause   []fakeOSError `json:"root_cause,omitempty"`
	BytesWanted int64         `json:"bytes_wanted,omitempty"`
	BytesLimit  int64         `json:"bytes_limit,omitempty"`
	Durability  string        `json:"durability,omitempty"`
}

// fakeItemResult is one item of a bulk response.
type fakeItemResult struct {
	Index   string       `json:"_index"`
	ID      string       `json:"_id,omitempty"`
	Version int          `json:"_version,omitempty"`
	Result  string       `json:"result,omitempty"`
	Status  int          `json:"status"`
	Error   *fakeOSError `json:"error,omitempty"`
}

// rejection is the error a write pool refuses a task with.
func (n *fakeOSNode) rejection(p *fakePool) fakeOSError {
	return fakeOSError{
		Type: "es_rejected_execution_exception",
		Reason: fmt.Sprintf("rejected execution of org.opensearch.action.bulk.TransportShardBulkAction on "+
			"OpenSearchThreadPoolExecutor[name = %s/%s, queue capacity = %d, "+
			"org.opensearch.common.util.concurrent.OpenSearchThreadPoolExecutor[Running, pool size = %d, "+
			"active threads = %d, queued tasks = %d, completed tasks = %d]]",
			n.name, p.name, p.cfg.queueCapacity(), p.threads(), p.active.Load(), p.queued.Load(), p.completed.Load()),
	}
}

func errorResponse(status int, e fakeOSError) (*http.Response, error) {
	root := e
	e.RootCause = []fakeOSError{root}
	body, err := json.Marshal(map[string]any{"error": e, "status": status})
	if err != nil {
		return nil, err
	}

	return jsonResponse(status, string(body)), nil
}

// wire holds a bulk response for the time it spends on the network; see
// fakeOSConfig.WireDelay.
func (c *fakeOpenSearch) wire(ctx context.Context) {
	if c.cfg.WireDelay <= 0 {
		return
	}
	timer := time.NewTimer(rand.N(c.cfg.WireDelay))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// cost is what indexing size bytes keeps one of n's write threads for.
func (c *fakeOpenSearch) cost(n *fakeOSNode, size int) time.Duration {
	work := c.cfg.Fixed + time.Duration(size)*c.cfg.PerByte
	if c.cfg.Jitter > 0 {
		work += rand.N(c.cfg.Jitter)
	}
	if n.index < len(c.cfg.Slowdown) && c.cfg.Slowdown[n.index] > 0 {
		work = time.Duration(float64(work) * c.cfg.Slowdown[n.index])
	}

	return work
}

// reserve counts a request body of size bytes against the node's in_flight_requests
// breaker and its parent, or trips the one it would take over its limit.
func (n *fakeOSNode) reserve(size int64) (fakeOSError, bool) {
	if !n.inFlight.add(size) {
		return n.breakerError("in_flight_requests", size, &n.inFlight), false
	}
	if !n.parent.add(size) {
		n.inFlight.estimated.Add(-size)

		return n.breakerError("parent", size, &n.parent), false
	}

	return fakeOSError{}, true
}

func (n *fakeOSNode) release(size int64) {
	n.inFlight.estimated.Add(-size)
	n.parent.estimated.Add(-size)
}

func (n *fakeOSNode) breakerError(name string, size int64, b *fakeBreaker) fakeOSError {
	wanted := b.estimated.Load() + size

	return fakeOSError{
		Type: "circuit_breaking_exception",
		Reason: fmt.Sprintf("[%s] Data too large, data for [<http_request>] would be [%d/%db], which is larger than the limit of [%d/%db]",
			name, wanted, wanted, b.limit, b.limit),
		BytesWanted: wanted, BytesLimit: b.limit, Durability: "TRANSIENT",
	}
}

// bulk runs a bulk request received by node n.
func (c *fakeOpenSearch) bulk(n *fakeOSNode, req *http.Request, defaultIndex string) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	size := int64(len(body))
	received := time.Now()

	n.bulkRequests.Add(1)
	out := n.outstanding.Add(1)
	defer n.outstanding.Add(-1)
	raiseTo(&n.peakOutstanding, out)
	n.outstandingSum.Add(out)

	if e, ok := n.reserve(size); !ok {
		n.breakerRejects.Add(1)

		return errorResponse(http.StatusTooManyRequests, e)
	}
	defer n.release(size)

	n.coordinating.Add(size)
	n.coordinatingNow.Add(size)
	defer n.coordinatingNow.Add(-size)

	items := parseFakeBulk(body, defaultIndex)
	results := make([]fakeItemResult, len(items))
	for i, it := range items {
		results[i] = fakeItemResult{Index: it.index, ID: it.id, Version: 1, Result: "created", Status: http.StatusCreated}
		switch it.action {
		case actionUpdate:
			results[i].Result, results[i].Status = "updated", http.StatusOK
		case actionDelete:
			results[i].Result, results[i].Status = "deleted", http.StatusOK
		}
	}

	if !c.cfg.RejectItems {
		pool := n.pools[poolNameWrite]
		if !pool.run(req.Context(), c.cost(n, int(size))) {
			n.poolRejects.Add(1)

			return errorResponse(http.StatusTooManyRequests, n.rejection(pool))
		}
		n.primary.Add(size)
		n.indexedItems.Add(int64(len(items)))

		return c.bulkResponse(received, results, false)
	}

	// Split the request by the node each item's shard is on, and run each part on
	// that node's write pool.
	parts := map[*fakeOSNode][]int{}
	for i, it := range items {
		owner := n
		if m, ok := c.shardMaps[it.index]; ok {
			key := it.id
			if it.routing != nil {
				key = *it.routing
			}
			owner = c.nodeOf(m.Shard(key))
		}
		parts[owner] = append(parts[owner], i)
	}

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		rejected int
	)
	ctx := req.Context()
	for owner, idx := range parts {
		wg.Go(func() {
			partBytes := 0
			for _, i := range idx {
				partBytes += items[i].bytes
			}
			pool := owner.pools[poolNameWrite]
			if pool.run(ctx, c.cost(owner, partBytes)) {
				owner.primary.Add(int64(partBytes))
				owner.indexedItems.Add(int64(len(idx)))

				return
			}
			e := owner.rejection(pool)
			mu.Lock()
			defer mu.Unlock()
			for _, i := range idx {
				results[i] = fakeItemResult{Index: items[i].index, ID: items[i].id, Status: http.StatusTooManyRequests, Error: &e}
			}
			rejected += len(idx)
			owner.itemRejects.Add(int64(len(idx)))
		})
	}
	wg.Wait()
	if rejected > 0 {
		n.itemRejectedReqs.Add(1)
	}

	return c.bulkResponse(received, results, rejected > 0)
}

// bulkResponse answers a bulk request received at received. Its took is, as
// OpenSearch's is, the milliseconds from then to now, time in the write queue
// included.
func (c *fakeOpenSearch) bulkResponse(received time.Time, results []fakeItemResult, errs bool) (*http.Response, error) {
	items := make([]map[string]fakeItemResult, len(results))
	for i, r := range results {
		items[i] = map[string]fakeItemResult{actionIndex: r}
	}

	return jsonOK(map[string]any{"took": time.Since(received).Milliseconds(), "errors": errs, "items": items})
}

// fakeOSNodeTruth is what a node of a fakeOpenSearch saw since the last reset,
// read from its counters.
type fakeOSNodeTruth struct {
	Name string
	// BulkRequests counts the bulk requests the node received; PeakOutstanding is
	// the most it held at once, and MeanOutstanding the mean it held as one arrived.
	BulkRequests, PeakOutstanding int64
	MeanOutstanding               float64
	// The write pool's counters: the most threads at work and the longest queue at
	// once, the tasks refused and completed, and the time threads spent at work and
	// tasks spent queued.
	PeakActive, PeakQueue, Rejected, Completed int64
	Busy, Wait                                 time.Duration
	// IndexedBytes and IndexedItems are what the node indexed on its shards.
	IndexedBytes, IndexedItems int64
	// PoolRejects and BreakerRejects count requests refused with a 429, by the write
	// queue and by a breaker; ItemRejects counts items refused with a 429.
	PoolRejects, BreakerRejects, ItemRejects int64
	// InFlightTrips and ParentTrips count the breakers' trips.
	InFlightTrips, ParentTrips int64
	// StatsPolls and InfoPolls count the node statistics and node info requests
	// the node answered.
	StatsPolls, InfoPolls int64

	// outstandingSum is the sum MeanOutstanding is taken from.
	outstandingSum int64
}

// read returns the node's counters as they stand, from its start; the peaks are
// those since the last reset.
func (n *fakeOSNode) read() fakeOSNodeTruth {
	p := n.pools[poolNameWrite]

	return fakeOSNodeTruth{
		Name:            n.name,
		BulkRequests:    n.bulkRequests.Load(),
		PeakOutstanding: n.peakOutstanding.Load(),
		PeakActive:      p.peakActive.Load(),
		PeakQueue:       p.peakQueue.Load(),
		Rejected:        p.rejected.Load(),
		Completed:       p.completed.Load(),
		Busy:            time.Duration(p.busyNanos.Load()),
		Wait:            time.Duration(p.waitNanos.Load()),
		IndexedBytes:    n.primary.Load(),
		IndexedItems:    n.indexedItems.Load(),
		PoolRejects:     n.poolRejects.Load(),
		BreakerRejects:  n.breakerRejects.Load(),
		ItemRejects:     n.itemRejects.Load(),
		InFlightTrips:   n.inFlight.tripped.Load(),
		ParentTrips:     n.parent.tripped.Load(),
		StatsPolls:      n.statsPolls.Load(),
		InfoPolls:       n.infoPolls.Load(),
		outstandingSum:  n.outstandingSum.Load(),
	}
}

// truth reads what each node saw since the last reset, or since the cluster was
// built.
func (c *fakeOpenSearch) truth() []fakeOSNodeTruth {
	out := make([]fakeOSNodeTruth, len(c.nodes))
	for i, n := range c.nodes {
		cur, base := n.read(), n.base
		t := fakeOSNodeTruth{
			Name:            n.name,
			BulkRequests:    cur.BulkRequests - base.BulkRequests,
			PeakOutstanding: cur.PeakOutstanding,
			PeakActive:      cur.PeakActive,
			PeakQueue:       cur.PeakQueue,
			Rejected:        cur.Rejected - base.Rejected,
			Completed:       cur.Completed - base.Completed,
			Busy:            cur.Busy - base.Busy,
			Wait:            cur.Wait - base.Wait,
			IndexedBytes:    cur.IndexedBytes - base.IndexedBytes,
			IndexedItems:    cur.IndexedItems - base.IndexedItems,
			PoolRejects:     cur.PoolRejects - base.PoolRejects,
			BreakerRejects:  cur.BreakerRejects - base.BreakerRejects,
			ItemRejects:     cur.ItemRejects - base.ItemRejects,
			InFlightTrips:   cur.InFlightTrips - base.InFlightTrips,
			ParentTrips:     cur.ParentTrips - base.ParentTrips,
			StatsPolls:      cur.StatsPolls - base.StatsPolls,
			InfoPolls:       cur.InfoPolls - base.InfoPolls,
			outstandingSum:  cur.outstandingSum - base.outstandingSum,
		}
		if t.BulkRequests > 0 {
			t.MeanOutstanding = float64(t.outstandingSum) / float64(t.BulkRequests)
		}
		out[i] = t
	}

	return out
}

// reset starts what truth reports over from now, as a test does to measure a run
// once it has settled. It changes nothing a node reports to the transport, whose
// counters, like OpenSearch's, only grow: the transport reads the change between
// polls, and a counter that fell would read as negative work. reset and truth must
// be called from one goroutine at a time.
func (c *fakeOpenSearch) reset() {
	for _, n := range c.nodes {
		p := n.pools[poolNameWrite]
		p.peakActive.Store(p.active.Load())
		p.peakQueue.Store(p.queued.Load())
		n.peakOutstanding.Store(n.outstanding.Load())
		n.base = n.read()
	}
}

// raiseTo raises m to v when v is larger.
func raiseTo(m *atomic.Int64, v int64) {
	for {
		cur := m.Load()
		if v <= cur || m.CompareAndSwap(cur, v) {
			return
		}
	}
}
