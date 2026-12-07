// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchtransport

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// patternTestPlacement is a cluster of five indexes with one primary and one
// replica per shard on distinct nodes: logs-* hold nodes a and b, metrics-*
// hold b and c, and .hidden-1 holds c and a.
func patternTestPlacement() map[string]*indexShardPlacement {
	two := func(p, r string) *indexShardPlacement {
		return &indexShardPlacement{Nodes: map[string]*shardNodeInfo{
			p: {Primaries: 1},
			r: {Replicas: 1},
		}}
	}
	return map[string]*indexShardPlacement{
		"logs-1":    two("a", "b"),
		"logs-2":    two("a", "b"),
		"metrics-1": two("b", "c"),
		"orders":    two("b", "c"),
		".hidden-1": two("c", "a"),
	}
}

func TestIsIndexPattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		key  string
		want bool
	}{
		{"logs-1", false},
		{"logs-*", true},
		{"a,b", true},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isIndexPattern(tt.key))
		})
	}
}

func TestMatchIndexWildcard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{"logs-*", "logs-1", true},
		{"logs-*", "logs-", true},
		{"logs-*", "log", false},
		{"*-1", "logs-1", true},
		{"*-1", "logs-2", false},
		{"lo*-1", "logs-1", true},
		{"lo*-1", "lo-1", true},
		{"lo*-1", "lo-2", false},
		{"*a*b*", "xxaxxbxx", true},
		{"*a*b*", "xxbxxaxx", false},
		{"*", "anything", true},
		{"**", "anything", true},
		{"a*a", "a", false},
		{"a*a", "aa", true},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"/"+tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, matchIndexWildcard(tt.pattern, tt.name))
		})
	}
}

func TestResolveIndexPattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		pattern   string
		wantOK    bool
		wantNodes map[string]shardNodeInfo
	}{
		{
			name:      "prefix wildcard",
			pattern:   "logs-*",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Primaries: 2}, "b": {Replicas: 2}},
		},
		{
			name:      "suffix wildcard",
			pattern:   "*-1",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Primaries: 1}, "b": {Primaries: 1, Replicas: 1}, "c": {Replicas: 1}},
		},
		{
			name:      "middle wildcard",
			pattern:   "m*-1",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"b": {Primaries: 1}, "c": {Replicas: 1}},
		},
		{
			name:      "multiple wildcards",
			pattern:   "*o*-*",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Primaries: 2}, "b": {Replicas: 2}},
		},
		{
			name:      "comma list of exact names",
			pattern:   "logs-1,orders",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Primaries: 1}, "b": {Primaries: 1, Replicas: 1}, "c": {Replicas: 1}},
		},
		{
			name:      "comma list mixing glob and exact counts an overlap once",
			pattern:   "logs-*,logs-1",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Primaries: 2}, "b": {Replicas: 2}},
		},
		{
			name:      "star skips hidden indexes",
			pattern:   "*",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Primaries: 2}, "b": {Primaries: 2, Replicas: 2}, "c": {Replicas: 2}},
		},
		{
			name:      "dot glob matches hidden indexes",
			pattern:   ".hid*",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"c": {Primaries: 1}, "a": {Replicas: 1}},
		},
		{
			name:      "exact hidden name is allowed",
			pattern:   ".hidden-1,orders",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"a": {Replicas: 1}, "b": {Primaries: 1}, "c": {Primaries: 1, Replicas: 1}},
		},
		{name: "exclusion", pattern: "logs-*,-logs-1"},
		{name: "date math", pattern: "<logs-{now/d}>,orders"},
		{name: "_all", pattern: "_all,logs-*"},
		{name: "exact name absent (alias or data stream)", pattern: "logs-1,some-alias"},
		{
			name:      "repeated exact name counts once",
			pattern:   "orders,orders",
			wantOK:    true,
			wantNodes: map[string]shardNodeInfo{"b": {Primaries: 1}, "c": {Replicas: 1}},
		},
		{name: "no match", pattern: "nothing-*"},
		{name: "empty element", pattern: "logs-1,,orders"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			nodes, ok := resolveIndexPattern(tt.pattern, patternTestPlacement())
			require.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				require.Nil(t, nodes)
				return
			}
			got := make(map[string]shardNodeInfo, len(nodes))
			for n, info := range nodes {
				got[n] = *info
			}
			require.Equal(t, tt.wantNodes, got)
		})
	}
}

func TestUpdateFromDiscoveryPatternEntries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// features and budget configure the cache; zero budget keeps the default.
		features routingFeatures
		budget   int
		// requests is the request count recorded per pattern key.
		requests map[string]int
		// wantNodes is the resolved node count per key after one cycle; 0
		// means the entry stays unresolved.
		wantNodes map[string]int32
	}{
		{
			name:      "pattern entry gets summed placement",
			requests:  map[string]int{"logs-*": 1},
			wantNodes: map[string]int32{"logs-*": 2},
		},
		{
			name:      "flag off leaves the entry unresolved",
			features:  routingSkipPatternRouting,
			requests:  map[string]int{"logs-*": 1},
			wantNodes: map[string]int32{"logs-*": 0},
		},
		{
			name:      "budget fitting one glob resolves the busier one",
			budget:    5, // one glob x 5 indexes
			requests:  map[string]int{"logs-*": 3, "metrics-*": 9},
			wantNodes: map[string]int32{"logs-*": 0, "metrics-*": 2},
		},
		{
			name:      "budget fitting both resolves both",
			budget:    10,
			requests:  map[string]int{"logs-*": 3, "metrics-*": 9},
			wantNodes: map[string]int32{"logs-*": 2, "metrics-*": 2},
		},
		{
			name:      "exact comma list costs no budget",
			budget:    5,
			requests:  map[string]int{"logs-1,orders": 3, "metrics-*": 1},
			wantNodes: map[string]int32{"logs-1,orders": 3, "metrics-*": 2},
		},
		{
			name:      "exact comma list after an over-budget glob still resolves",
			budget:    5,
			requests:  map[string]int{"logs-*": 9, "metrics-*": 7, "logs-1,orders": 3},
			wantNodes: map[string]int32{"logs-*": 2, "metrics-*": 0, "logs-1,orders": 3},
		},
		{
			name:      "glob larger than the budget leaves exact lists resolvable",
			budget:    4,
			requests:  map[string]int{"logs-*": 9, "logs-1,orders": 3},
			wantNodes: map[string]int32{"logs-*": 0, "logs-1,orders": 3},
		},
		{
			name:      "equal request rates resolve in key order",
			budget:    5,
			requests:  map[string]int{"metrics-*": 4, "logs-*": 4},
			wantNodes: map[string]int32{"logs-*": 2, "metrics-*": 0},
		},
		{
			name:      "unresolvable pattern costs no budget",
			budget:    5,
			requests:  map[string]int{"logs-*,-logs-1": 9, "metrics-*": 1},
			wantNodes: map[string]int32{"logs-*,-logs-1": 0, "metrics-*": 2},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := newIndexCache(indexCacheConfig{features: tt.features})
			if tt.budget > 0 {
				c.patternMatchBudget = tt.budget
			}
			entries := make(map[string]*indexEntry, len(tt.requests))
			for key, n := range tt.requests {
				for range n {
					entries[key] = c.getOrCreate(key)
				}
			}

			c.updateFromDiscovery(patternTestPlacement(), 10, time.Now())

			for key, want := range tt.wantNodes {
				require.Equal(t, want, entries[key].shardNodeCount.Load(), key)
				if want == 0 {
					require.Nil(t, entries[key].shardNodeNames.Load(), key)
				}
			}
		})
	}
}

func TestUpdateFromDiscoveryPatternNodeCounts(t *testing.T) {
	t.Parallel()

	c := newIndexCache(indexCacheConfig{})
	entry := c.getOrCreate("logs-*")
	placement := patternTestPlacement()

	c.updateFromDiscovery(placement, 10, time.Now())
	require.Equal(t, int32(2), entry.shardNodeCount.Load())
	require.Equal(t, shardNodeInfo{Primaries: 2}, *entry.shardNodeInfoFor("a"))

	// A new matching index in the next cycle is counted; the previous
	// cycle's tally is replaced, not added to.
	placement["logs-3"] = &indexShardPlacement{Nodes: map[string]*shardNodeInfo{"c": {Primaries: 1}}}
	c.updateFromDiscovery(placement, 10, time.Now())
	require.Equal(t, int32(3), entry.shardNodeCount.Load())
	require.Equal(t, shardNodeInfo{Primaries: 1}, *entry.shardNodeInfoFor("c"))
	require.Equal(t, shardNodeInfo{Primaries: 2}, *entry.shardNodeInfoFor("a"))
}

// patternRouter is one router under test, with a way to feed it discovery
// data and route a search path.
type patternRouter struct {
	// update runs one discovery cycle. Pattern entries exist only once a
	// request has named them, so callers route (or getOrCreate) first.
	update func(map[string]*indexShardPlacement)
	cache  *indexCache
	route  func(t *testing.T, path string) string
	conn   func(name string) *Connection
}

// patternRTT is the RTT of a node the test does not name. Nodes in one test
// share it unless the test passes its own RTT per node.
const patternRTT = 300 * time.Microsecond

// patternCwnd is the search-pool congestion window every test node reports.
const patternCwnd = 32

// newPatternRouters returns a poolRouter and an IndexRouter over nodes a, b and
// c, past pool quorum (poolInfoReady true) with a real cwnd, so inFlight and RTT
// weigh in the score. rtts overrides the RTT of the nodes it names.
func newPatternRouters(t *testing.T, features routingFeatures, rtts map[string]time.Duration) map[string]patternRouter {
	t.Helper()

	ready := &atomic.Bool{}
	ready.Store(true)

	names := []string{"a", "b", "c"}
	mkConns := func() []*Connection {
		conns := make([]*Connection, len(names))
		for i, n := range names {
			rtt := patternRTT
			if d, ok := rtts[n]; ok {
				rtt = d
			}
			conns[i] = makeTestConn(t, "http://"+n+":9200", n, rtt)
			conns[i].Name = n
			conns[i].pools.getOrCreate(poolSearch).cwnd.Store(patternCwnd)
		}
		sortConnectionsByRTT(conns)
		return conns
	}
	eval := func(p Policy) func(*testing.T, string) string {
		return func(t *testing.T, path string) string {
			t.Helper()
			req, err := http.NewRequest(http.MethodGet, path, nil)
			require.NoError(t, err)
			hop, err := p.Eval(t.Context(), req)
			require.NoError(t, err)
			require.NotNil(t, hop.Conn)
			return hop.Conn.Name
		}
	}

	poolCache := newIndexCache(indexCacheConfig{features: features})
	conns := mkConns()
	inner := &mockPolicy{hop: NextHop{Conn: conns[0]}, enabled: true}
	pr := wrapWithRouter(inner, poolCache, &shardCostForReads, poolSearch, nil).(*poolRouter)
	pr.mu.sortedConns = conns
	pr.poolInfoReady = ready

	ir := newIndexRouter(indexCacheConfig{features: features})
	ir.poolName = poolSearch
	irConns := mkConns()
	ir.mu.activeConns = irConns
	ir.config.poolInfoReady = ready
	find := func(cs []*Connection) func(string) *Connection {
		return func(name string) *Connection {
			for _, c := range cs {
				if c.Name == name {
					return c
				}
			}
			return nil
		}
	}

	return map[string]patternRouter{
		"poolRouter": {
			cache:  poolCache,
			update: func(p map[string]*indexShardPlacement) { pr.updateShardPlacement(p, 3) },
			route:  eval(pr),
			conn:   find(conns),
		},
		"IndexRouter": {
			cache:  ir.cache,
			update: func(p map[string]*indexShardPlacement) { ir.cache.updateFromDiscovery(p, 3, time.Now()) },
			route:  eval(ir),
			conn:   find(irConns),
		},
	}
}

func mixedShards() *shardNodeInfo { return &shardNodeInfo{Primaries: 1, Replicas: 1} }

// TestPatternRoutingPrefersHolders routes wildcard and comma-list searches and
// checks the coordinator is a node that holds target shards, and that among
// holders RTT and load still decide.
func TestPatternRoutingPrefersHolders(t *testing.T) {
	t.Parallel()

	// Without placement, rendezvous picks "a" for logs-* and "c" for
	// logs-1,logs-2, so each fixture puts the holders elsewhere and a router
	// that ignores placement fails.
	//
	// wildcard: "b" and "c" hold logs-*; "a" holds only the unrelated index.
	wildcard := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"b": mixedShards(), "c": mixedShards()}},
		"logs-2": {Nodes: map[string]*shardNodeInfo{"b": mixedShards(), "c": mixedShards()}},
		"other":  {Nodes: map[string]*shardNodeInfo{"a": mixedShards()}},
	}
	// list: "a" and "b" hold the two listed indexes; "c" holds only another.
	list := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"a": mixedShards(), "b": mixedShards()}},
		"logs-2": {Nodes: map[string]*shardNodeInfo{"a": mixedShards(), "b": mixedShards()}},
		"other":  {Nodes: map[string]*shardNodeInfo{"c": mixedShards()}},
	}
	// skewed: "b" holds the larger share of logs-*, "c" a smaller one.
	skewed := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"b": mixedShards(), "c": mixedShards()}},
		"logs-2": {Nodes: map[string]*shardNodeInfo{"b": mixedShards()}},
		"logs-3": {Nodes: map[string]*shardNodeInfo{"b": mixedShards()}},
		"other":  {Nodes: map[string]*shardNodeInfo{"a": mixedShards()}},
	}

	tests := []struct {
		name      string
		placement map[string]*indexShardPlacement
		path      string
		rtts      map[string]time.Duration
		// busy is the inFlight count placed on each named node.
		busy map[string]int
		// want lists the nodes the route may pick; every draw must be one.
		want []string
	}{
		{name: "wildcard holder beats non-holder", placement: wildcard, path: "/logs-*/_search", want: []string{"b", "c"}},
		{name: "comma list holder beats non-holder", placement: list, path: "/logs-1,logs-2/_search", want: []string{"a", "b"}},
		{
			name: "idle near holder beats far holder", placement: wildcard, path: "/logs-*/_search",
			rtts: map[string]time.Duration{"c": 80 * time.Millisecond}, want: []string{"b"},
		},
		{
			name: "idle holder beats saturated holder", placement: wildcard, path: "/logs-*/_search",
			busy: map[string]int{"b": patternCwnd - 1}, want: []string{"c"},
		},
		{
			name: "saturated larger holder loses to a smaller holder", placement: skewed, path: "/logs-*/_search",
			busy: map[string]int{"b": patternCwnd - 1}, want: []string{"c"},
		},
	}
	for _, tt := range tests {
		for rname, r := range newPatternRouters(t, 0, tt.rtts) {
			t.Run(tt.name+"/"+rname, func(t *testing.T) {
				t.Parallel()
				r.cache.getOrCreate(extractIndexFromPath(tt.path))
				r.update(tt.placement)
				for node, n := range tt.busy {
					for range n {
						r.conn(node).addInFlight(poolSearch)
					}
				}
				for range 50 {
					require.Contains(t, tt.want, r.route(t, tt.path))
				}
			})
		}
	}
}

// TestPatternRoutingSpreadsTies checks equal holders share the traffic.
func TestPatternRoutingSpreadsTies(t *testing.T) {
	t.Parallel()

	// "a" and "b" each hold 2 of the 2 target shards; "c" holds none.
	placement := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"a": {Primaries: 1}, "b": {Replicas: 1}}},
		"logs-2": {Nodes: map[string]*shardNodeInfo{"b": {Primaries: 1}, "a": {Replicas: 1}}},
	}
	const draws = 2000

	for rname, r := range newPatternRouters(t, 0, nil) {
		t.Run(rname, func(t *testing.T) {
			t.Parallel()
			r.cache.getOrCreate("logs-*")
			r.update(placement)
			counts := map[string]int{}
			for range draws {
				counts[r.route(t, "/logs-*/_search")]++
			}
			require.Zero(t, counts["c"], "%v", counts)
			require.Greater(t, counts["a"], draws/4, "%v", counts)
			require.Greater(t, counts["b"], draws/4, "%v", counts)
		})
	}
}

func TestPatternRoutingFlagOffRestoresRendezvous(t *testing.T) {
	t.Parallel()

	// "c" is the only holder. The unresolved rendezvous winner for logs-* is
	// whatever a router with no placement picks; the test requires that pick
	// to differ from "c" (checked below), so the two outcomes are distinguishable.
	placement := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"c": {Primaries: 1}}},
		"logs-2": {Nodes: map[string]*shardNodeInfo{"c": {Primaries: 1}}},
	}

	for rname, on := range newPatternRouters(t, 0, nil) {
		off := newPatternRouters(t, routingSkipPatternRouting, nil)[rname]
		bare := newPatternRouters(t, 0, nil)[rname] // never given placement
		t.Run(rname, func(t *testing.T) {
			t.Parallel()
			on.cache.getOrCreate("logs-*")
			off.cache.getOrCreate("logs-*")
			on.update(placement)
			off.update(placement)

			require.Equal(t, "c", on.route(t, "/logs-*/_search"))
			// Off routes exactly as an unknown index does today.
			want := bare.route(t, "/logs-*/_search")
			require.NotEqual(t, "c", want, "fixture: rendezvous pick must differ from the holder")
			require.Equal(t, want, off.route(t, "/logs-*/_search"))
		})
	}
}

// TestNamedIndexRoutingUnchangedByPatternRouting checks a named index keeps its
// own placement, not a pattern tally, and still routes to its holder.
func TestNamedIndexRoutingUnchangedByPatternRouting(t *testing.T) {
	t.Parallel()

	placement := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"b": {Primaries: 1}}},
		"logs-2": {Nodes: map[string]*shardNodeInfo{"a": {Primaries: 1}, "c": {Replicas: 1}}},
	}
	for rname, r := range newPatternRouters(t, 0, nil) {
		t.Run(rname, func(t *testing.T) {
			t.Parallel()
			entry := r.cache.getOrCreate("logs-1")
			r.cache.getOrCreate("logs-*")
			r.update(placement)

			require.Equal(t, int32(1), entry.shardNodeCount.Load())
			require.Equal(t, shardNodeInfo{Primaries: 1}, *entry.shardNodeInfoFor("b"))
			require.Nil(t, entry.shardNodeInfoFor("a"))
			for range 50 {
				require.Equal(t, "b", r.route(t, "/logs-1/_search"))
			}
		})
	}
}
