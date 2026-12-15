// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchtransport

import (
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fleetRouter is one client's router in a fleet: route returns the node a
// request for path goes to, and place gives the router's index cache shard
// placement, as discovery does.
type fleetRouter struct {
	policy Policy
	route  func(t *testing.T, path string) string
	place  func(placement map[string]*indexShardPlacement)
}

// fleetRouterKinds are the routers that route a request by its index.
// DocRouter routes only requests that name a document.
var fleetRouterKinds = []string{"poolRouter", "IndexRouter", "DocRouter"}

// newFleetRouters builds n routers of one kind, each its own client over the
// same nodes with identical, idle state, as a fleet of pods sees one cluster.
// overrides are per-index fan-out overrides for every router.
func newFleetRouters(t *testing.T, kind string, n int, names []string, overrides map[string]int) []fleetRouter {
	t.Helper()

	ready := &atomic.Bool{}
	ready.Store(true)

	mkConns := func() []*Connection {
		conns := make([]*Connection, len(names))
		for i, name := range names {
			conns[i] = makeTestConn(t, "http://"+name+":9200", name, 300*time.Microsecond)
			conns[i].Name = name
			conns[i].pools.getOrCreate(poolSearch).cwnd.Store(32)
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

	routers := make([]fleetRouter, n)
	for i := range routers {
		conns := mkConns()
		cfg := indexCacheConfig{overrides: overrides}
		switch kind {
		case "poolRouter":
			cache := newIndexCache(cfg)
			inner := &mockPolicy{hop: NextHop{Conn: conns[0]}, enabled: true}
			pr := wrapWithRouter(inner, cache, &shardCostForReads, poolSearch, nil).(*poolRouter)
			pr.mu.sortedConns = conns
			pr.poolInfoReady = ready
			routers[i] = fleetRouter{policy: pr, route: eval(pr), place: placeInto(cache, len(conns))}
		case "IndexRouter":
			ir := newIndexRouter(cfg)
			ir.poolName = poolSearch
			ir.mu.activeConns = conns
			ir.config.poolInfoReady = ready
			routers[i] = fleetRouter{policy: ir, route: eval(ir), place: placeInto(ir.cache, len(conns))}
		case "DocRouter":
			dr := newDocRouter(newIndexCache(cfg), 0)
			dr.poolName = poolSearch
			dr.mu.activeConns = conns
			dr.config.poolInfoReady = ready
			routers[i] = fleetRouter{policy: dr, route: eval(dr), place: placeInto(dr.cache, len(conns))}
		default:
			t.Fatalf("unknown router kind %q", kind)
		}
	}
	return routers
}

// placeInto returns a func that gives cache placement as a discovery cycle
// does. Discovery updates only the entries that exist, so it registers each
// placed name first, as an earlier request would have.
func placeInto(cache *indexCache, activeNodes int) func(map[string]*indexShardPlacement) {
	return func(placement map[string]*indexShardPlacement) {
		for name := range placement {
			cache.register(name)
		}
		cache.updateFromDiscovery(placement, activeNodes, time.Now())
	}
}

// TestFleetSpreadsRequestsWithNoKnownHolder sends the same request from every
// client in a fleet, all idle and reading the same cluster state. When no node
// the request could go to is known to hold its data, there is nothing to prefer,
// and every client must spread its picks over the nodes as for a request with no
// index, rather than all hashing the request's key to the same node. When some
// node holds the data, picks keep to the holders; a fan-out override keeps its
// fixed candidate set.
func TestFleetSpreadsRequestsWithNoKnownHolder(t *testing.T) {
	t.Parallel()

	const (
		clients    = 20
		perClient  = 50
		totalDraws = clients * perClient
	)
	names := make([]string, 10)
	for i := range names {
		names[i] = fmt.Sprintf("n%02d", i)
	}
	// "logs-1" is on n03 and n07. "gone-1" is on nodes no client connects to.
	// Neither "my-alias" nor "not-created-yet" is in placement.
	placement := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"n03": {Primaries: 1}, "n07": {Replicas: 1}}},
		"gone-1": {Nodes: map[string]*shardNodeInfo{"x01": {Primaries: 1}, "x02": {Replicas: 1}}},
	}

	type shape int
	const (
		spread   shape = iota // every node used, none above maxShare
		holders               // every pick among only
		fixedSet              // exactly fixed distinct nodes
	)
	const maxShare = 0.25 // uniform over 10 nodes is 10% each
	searchKinds := []string{"poolRouter", "IndexRouter"}
	docKinds := []string{"poolRouter", "DocRouter"}
	holderNodes := []string{"n03", "n07"}

	tests := []struct {
		name      string
		path      string
		kinds     []string // routers the case applies to; nil for every kind
		overrides map[string]int
		want      shape
		only      []string
		fixed     int
	}{
		{name: "search on an alias", path: "/my-alias/_search", kinds: searchKinds, want: spread},
		{name: "search on an index not created yet", path: "/not-created-yet/_search", kinds: searchKinds, want: spread},
		{name: "search on an index on unconnected nodes", path: "/gone-1/_search", kinds: searchKinds, want: spread},
		{name: "document through an alias", path: "/my-alias/_doc/42", kinds: docKinds, want: spread},
		{name: "document in an index on unconnected nodes", path: "/gone-1/_doc/42", kinds: docKinds, want: spread},
		{name: "search on an index with placement", path: "/logs-1/_search", kinds: searchKinds, want: holders, only: holderNodes},
		{name: "document in an index with placement", path: "/logs-1/_doc/42", kinds: docKinds, want: holders, only: holderNodes},
		{
			// An override keeps rendezvous over a fixed set of 3, which the
			// per-client jitter rotation spreads within.
			name: "fan-out override keeps its candidate set", path: "/my-alias/_search",
			kinds: searchKinds, overrides: map[string]int{"my-alias": 3}, want: fixedSet, fixed: 3,
		},
	}

	for _, tt := range tests {
		for _, kind := range fleetRouterKinds {
			if tt.kinds != nil && !slices.Contains(tt.kinds, kind) {
				continue
			}
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				fleet := newFleetRouters(t, kind, clients, names, tt.overrides)
				counts := make(map[string]int, len(names))
				for _, r := range fleet {
					r.place(placement)
					for range perClient {
						counts[r.route(t, tt.path)]++
					}
				}

				switch tt.want {
				case spread:
					require.Len(t, counts, len(names), "%v", counts)
					for node, n := range counts {
						require.LessOrEqual(t, float64(n)/totalDraws, maxShare, "node %q: %v", node, counts)
					}
				case holders:
					for node := range counts {
						require.Contains(t, tt.only, node, "%v", counts)
					}
				case fixedSet:
					require.Len(t, counts, tt.fixed, "%v", counts)
				}
			})
		}
	}
}

// BenchmarkEvalNoKnownHolder measures a request for a name no connection is
// known to hold, which takes the no-index selection.
func BenchmarkEvalNoKnownHolder(b *testing.B) {
	names := make([]string, 30)
	for i := range names {
		names[i] = fmt.Sprintf("n%02d", i)
	}
	t := &testing.T{} // newFleetRouters only uses t to fail setup, which cannot fail here
	for _, bc := range []struct{ kind, path string }{
		{"poolRouter", "/my-alias/_search"},
		{"IndexRouter", "/my-alias/_search"},
		{"DocRouter", "/my-alias/_doc/42"},
	} {
		r := newFleetRouters(t, bc.kind, 1, names, nil)[0]
		req, err := http.NewRequest(http.MethodGet, bc.path, nil)
		require.NoError(b, err)
		b.Run(bc.kind, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := r.policy.Eval(b.Context(), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
