// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build integration && (core || opensearchapi)

package opensearchapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi/testutil"
	"github.com/opensearch-project/opensearch-go/v5/opensearchtransport"
	transporttestutil "github.com/opensearch-project/opensearch-go/v5/opensearchtransport/testutil"
)

type mgetShardLookup interface {
	LookupShard(index, key string, dst *[]*opensearchtransport.ShardTarget) error
}

type mgetDoneRecorder struct {
	opensearchapi.BaseMGetObserver

	mu   sync.Mutex
	done []opensearchapi.MGetDoneEvent
}

func (r *mgetDoneRecorder) OnMGetDone(_ context.Context, e opensearchapi.MGetDoneEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = append(r.done, e)
}

func (r *mgetDoneRecorder) last(t *testing.T) opensearchapi.MGetDoneEvent {
	t.Helper()

	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.done, "the direct driver answered no mget")

	return r.done[len(r.done)-1]
}

// shardPlacement is where the copies of one shard are: the primary's node, and
// every node with a copy, the primary's included, sorted.
type shardPlacement struct {
	primary string
	nodes   []string
}

// placementOf turns a layout, the data-node positions of each shard's copies
// with the primary first, into the placement it names on nodes.
func placementOf(nodes []string, layout [][]int) map[int]shardPlacement {
	want := make(map[int]shardPlacement, len(layout))
	for shard, copies := range layout {
		p := shardPlacement{primary: nodes[copies[0]]}
		for _, n := range copies {
			p.nodes = append(p.nodes, nodes[n])
		}
		slices.Sort(p.nodes)
		want[shard] = p
	}

	return want
}

// dataNodes returns the names of the cluster's data nodes, sorted.
func dataNodes(t *testing.T, ctx context.Context, client *opensearchapi.Client) []string {
	t.Helper()

	resp, err := client.Cat.Nodes(ctx, &opensearchapi.CatNodesReq{
		Params: &opensearchapi.CatNodesParams{DebugParams: opensearchapi.DebugParams{
			Format: opensearchapi.CatRespFormatJSON, H: []string{"name", "node.role"},
		}},
	})
	require.NoError(t, err)

	var names []string
	for _, r := range resp.Records {
		if r.Name != nil && r.NodeRole != nil && strings.Contains(*r.NodeRole, "d") {
			names = append(names, *r.Name)
		}
	}
	slices.Sort(names)

	return names
}

// awaitSettled waits until every copy of index is started and none is moving.
func awaitSettled(t *testing.T, ctx context.Context, client *opensearchapi.Client, index string, status opensearchapi.HealthStatus) {
	t.Helper()

	settled := true
	resp, err := client.Cluster.Health(ctx, &opensearchapi.ClusterHealthReq{
		Indices: []string{index},
		Params: &opensearchapi.ClusterHealthParams{
			TimeoutParams:               opensearchapi.TimeoutParams{Timeout: time.Minute},
			WaitForStatus:               status,
			WaitForNoRelocatingShards:   &settled,
			WaitForNoInitializingShards: &settled,
		},
	})
	require.NoError(t, err)
	require.False(t, resp.TimedOut, "the shards of %q did not settle: %+v", index, resp)
}

// serverPlacement returns where the server has the started copies of index.
func serverPlacement(t *testing.T, ctx context.Context, client *opensearchapi.Client, index string) map[int]shardPlacement {
	t.Helper()

	resp, err := client.Cat.Shards(ctx, &opensearchapi.CatShardsReq{
		Indices: []string{index},
		Params: &opensearchapi.CatShardsParams{DebugParams: opensearchapi.DebugParams{
			Format: opensearchapi.CatRespFormatJSON, H: []string{"shard", "prirep", "state", "node"},
		}},
	})
	require.NoError(t, err)

	got := make(map[int]shardPlacement)
	for _, r := range resp.Records {
		require.NotNil(t, r.Shard)
		require.NotNil(t, r.Prirep)
		require.NotNil(t, r.State)
		require.Equal(t, "STARTED", *r.State, "shard %q copy %q of %q", *r.Shard, *r.Prirep, index)
		require.NotNil(t, r.Node)

		shard, err := strconv.Atoi(*r.Shard)
		require.NoError(t, err)
		p := got[shard]
		if strings.HasPrefix(*r.Prirep, "p") {
			p.primary = *r.Node
		}
		p.nodes = append(p.nodes, *r.Node)
		slices.Sort(p.nodes)
		got[shard] = p
	}

	return got
}

// placeShards puts every copy of index's shards where layout says, on nodes,
// and returns the placement. index must have been created with no replicas,
// with rebalancing off and allocation limited to primaries, so that the server
// places no copy itself: the primaries are moved, then each replica is
// allocated by a reroute command, which the allocation setting does not stop.
func placeShards(
	t *testing.T, ctx context.Context, client *opensearchapi.Client, index string, nodes []string, layout [][]int,
) map[int]shardPlacement {
	t.Helper()

	want := placementOf(nodes, layout)
	reroute := func(commands []opensearchapi.ClusterRerouteCommand) {
		t.Helper()
		if len(commands) == 0 {
			return
		}
		resp, err := client.Cluster.Reroute(ctx, &opensearchapi.ClusterRerouteReq{
			Body: &opensearchapi.ClusterRerouteBody{Commands: commands},
		})
		require.NoError(t, err)
		require.True(t, resp.Acknowledged)
	}

	var moves []opensearchapi.ClusterRerouteCommand
	for shard, p := range serverPlacement(t, ctx, client, index) {
		if p.primary == want[shard].primary {
			continue
		}
		moves = append(moves, opensearchapi.ClusterRerouteCommand{Move: &opensearchapi.ClusterRerouteCommandMoveAction{
			Index: index, Shard: shard, FromNode: p.primary, ToNode: want[shard].primary,
		}})
	}
	reroute(moves)
	awaitSettled(t, ctx, client, index, opensearchapi.HealthStatusGreen)

	replicas := len(layout[0]) - 1
	if replicas > 0 {
		_, err := client.Indices.Settings.Put(ctx, &opensearchapi.IndicesPutSettingsReq{
			Indices:    []string{index},
			BodyReader: strings.NewReader(fmt.Sprintf(`{"index":{"number_of_replicas":%d}}`, replicas)),
		})
		require.NoError(t, err)

		var allocations []opensearchapi.ClusterRerouteCommand
		for shard, copies := range layout {
			for _, n := range copies[1:] {
				allocations = append(allocations, opensearchapi.ClusterRerouteCommand{
					AllocateReplica: &opensearchapi.ClusterRerouteCommandAllocateReplicaAction{
						Index: index, Shard: shard, Node: nodes[n],
					},
				})
			}
		}
		reroute(allocations)
		awaitSettled(t, ctx, client, index, opensearchapi.HealthStatusGreen)
	}

	require.Equal(t, want, serverPlacement(t, ctx, client, index), "the server placed the copies of %q as laid out", index)

	return want
}

// awaitTransportPlacement runs discovery until the transport's shard map of
// index agrees with want, as read for generated probe keys until every shard
// in want has been seen. It returns the transport's shard lookup.
func awaitTransportPlacement(
	t *testing.T, ctx context.Context, client *opensearchapi.Client, index string, want map[int]shardPlacement,
) mgetShardLookup {
	t.Helper()

	lookup, ok := client.Client.Transport.(mgetShardLookup)
	require.True(t, ok, "%T keeps no shard map", client.Client.Transport)

	var got map[int]shardPlacement
	err := transporttestutil.PollUntil(t, ctx, 100*time.Millisecond, 100, 0.1, func() (bool, error) {
		got = make(map[int]shardPlacement, len(want))
		var targets []*opensearchtransport.ShardTarget
		for i := 0; len(got) < len(want) && i < 64*len(want); i++ {
			if err := lookup.LookupShard(index, fmt.Sprintf("probe-%d", i), &targets); err != nil {
				return false, client.Client.DiscoverNodes(ctx)
			}
			var p shardPlacement
			for _, target := range targets {
				if target.Node == nil {
					return false, client.Client.DiscoverNodes(ctx)
				}
				if target.Primary {
					p.primary = target.Node.Name
				}
				p.nodes = append(p.nodes, target.Node.Name)
			}
			slices.Sort(p.nodes)
			got[targets[0].Shard] = p
		}
		if !mapsEqualPlacement(want, got) {
			return false, client.Client.DiscoverNodes(ctx)
		}

		return true, nil
	})
	require.NoError(t, err, "the transport never learned where the shards of %q are: want %v, last saw %v", index, want, got)

	return lookup
}

// mapsEqualPlacement reports whether a and b place every shard's copies alike.
func mapsEqualPlacement(a, b map[int]shardPlacement) bool {
	return maps.EqualFunc(a, b, func(p, q shardPlacement) bool {
		return p.primary == q.primary && slices.Equal(p.nodes, q.nodes)
	})
}

// TestMGetDirectAnswersAsTheCoordinatorDoes places every copy of an index's
// shards on named data nodes, indexes the same number of documents into each
// shard, and checks that the direct driver answers an mget as the coordinator
// does, and from as many nodes as the layout and the fan-out call for.
//
// The fewest-nodes cover reads each shard from one copy and reaches the fewest
// nodes that hold a copy of every shard; least-loaded spreads the documents of
// each shard over its copies, and so reaches every node that holds one. A
// realtime read of a segment-replicated index goes to the primary under either.
func TestMGetDirectAnswersAsTheCoordinatorDoes(t *testing.T) {
	recorder := &mgetDoneRecorder{}
	cfg := testutil.ClientConfig(t)
	cfg.MGet.Observer = recorder
	client, err := opensearchapi.NewClient(*cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	nodes := dataNodes(t, t.Context(), client)
	require.NotEmpty(t, nodes, "the cluster has no data nodes")

	const perShard = 5

	type fanOutWant struct {
		fewestNodes, leastLoaded int
	}

	tests := []struct {
		name       string
		segment    bool
		minVersion string
		// layout lists, for each shard, the data-node positions of its copies,
		// primary first. Every shard has the same number of copies.
		layout [][]int
		want   fanOutWant
	}{
		{
			name:   "one copy, every shard on one node",
			layout: [][]int{{0}, {0}, {0}, {0}},
			want:   fanOutWant{fewestNodes: 1, leastLoaded: 1},
		},
		{
			name:   "one copy, shards on two nodes",
			layout: [][]int{{0}, {1}, {0}, {1}},
			want:   fanOutWant{fewestNodes: 2, leastLoaded: 2},
		},
		{
			name:   "two copies, each node holds every shard",
			layout: [][]int{{0, 1}, {1, 0}, {0, 1}, {1, 0}},
			want:   fanOutWant{fewestNodes: 1, leastLoaded: 2},
		},
		{
			name:   "two copies, no node holds every shard",
			layout: [][]int{{0, 1}, {1, 2}, {2, 0}, {0, 1}},
			want:   fanOutWant{fewestNodes: 2, leastLoaded: 3},
		},
		{
			name:   "three copies on three nodes",
			layout: [][]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}, {0, 1, 2}},
			want:   fanOutWant{fewestNodes: 1, leastLoaded: 3},
		},
		{
			name:       "segment replication, primaries on two nodes",
			segment:    true,
			minVersion: "2.7.0",
			layout:     [][]int{{0, 1}, {1, 0}, {0, 1}, {1, 0}},
			want:       fanOutWant{fewestNodes: 2, leastLoaded: 2},
		},
		{
			name:       "segment replication, primaries on one node",
			segment:    true,
			minVersion: "2.7.0",
			layout:     [][]int{{0, 1}, {0, 1}, {0, 1}, {0, 1}},
			want:       fanOutWant{fewestNodes: 1, leastLoaded: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.minVersion != "" {
				testutil.SkipIfVersion(t, client, "<", tt.minVersion, "MGet direct with "+tt.name)
			}
			needed := 0
			for _, copies := range tt.layout {
				needed = max(needed, slices.Max(copies)+1)
			}
			if len(nodes) < needed {
				t.Skipf("the layout needs %d data nodes, the cluster has %d", needed, len(nodes))
			}

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()

			settings := fmt.Sprintf(`{"index":{"number_of_shards":%d,"number_of_replicas":0,`+
				`"routing.allocation.enable":"primaries","routing.rebalance.enable":"none"`, len(tt.layout))
			if tt.segment {
				settings += `,"replication.type":"SEGMENT"`
			}
			settings += `}}`

			index := testutil.MustUniqueString(t, "test-mget-direct")
			_, err := client.Indices.Create(ctx, opensearchapi.IndicesCreateReq{
				Index:      index,
				BodyReader: strings.NewReader(`{"settings":` + settings + `}`),
			})
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = client.Indices.Delete(context.WithoutCancel(ctx), &opensearchapi.IndicesDeleteReq{Indices: []string{index}})
			})
			awaitSettled(t, ctx, client, index, opensearchapi.HealthStatusGreen)

			placement := placeShards(t, ctx, client, index, nodes, tt.layout)
			lookup := awaitTransportPlacement(t, ctx, client, index, placement)

			// The same number of documents in each shard, every fifth routed by a
			// routing value rather than its id. Not refreshed: a realtime mget must
			// still find every document.
			counts := make(map[int]int, len(tt.layout))
			ops := make([]opensearchapi.MGetOperation, 0, perShard*len(tt.layout)+3)
			var targets []*opensearchtransport.ShardTarget
			for i := 0; len(ops) < perShard*len(tt.layout); i++ {
				require.Less(t, i, 1000*len(tt.layout), "no ids fill every shard")
				id := fmt.Sprintf("doc-%03d", i)
				key := id
				var routing *string
				if i%5 == 0 {
					r := fmt.Sprintf("r-%d", i)
					routing, key = &r, r
				}
				require.NoError(t, lookup.LookupShard(index, key, &targets))
				if counts[targets[0].Shard] == perShard {
					continue
				}
				counts[targets[0].Shard]++

				req := opensearchapi.IndexReq{Index: index, ID: id, Body: strings.NewReader(fmt.Sprintf(`{"n":%d}`, i))}
				if routing != nil {
					req.Params = &opensearchapi.IndexParams{Routing: []string{*routing}}
				}
				_, err := client.Doc.Index(ctx, req)
				require.NoError(t, err)
				ops = append(ops, opensearchapi.MGetOperation{ID: id, Index: &index, Routing: routing})
			}
			indexed := len(ops)
			missing := "no-such-doc"
			unknown := "no-such-index-for-mget"
			ops = append(ops,
				opensearchapi.MGetOperation{ID: missing, Index: &index},
				opensearchapi.MGetOperation{ID: "doc-001", Index: &unknown},
				ops[3],
			)
			req := opensearchapi.MGetReq{Body: &opensearchapi.MGetBody{Docs: ops}}

			want, err := client.Doc.MGet(opensearchapi.WithMGetDriver(ctx, opensearchapi.MGetDriverCoordinator), req)
			require.NoError(t, err)
			var wantRaw struct {
				Docs []json.RawMessage `json:"docs"`
			}
			require.NoError(t, json.Unmarshal(want.Inspect().Response.RawBody(), &wantRaw))

			fanOuts := []struct {
				fanOut    opensearchapi.MGetFanOut
				wantNodes int
			}{
				{fanOut: opensearchapi.MGetFanOutFewestNodes, wantNodes: tt.want.fewestNodes},
				{fanOut: opensearchapi.MGetFanOutLeastLoaded, wantNodes: tt.want.leastLoaded},
			}
			for _, fo := range fanOuts {
				t.Run(fo.fanOut.String(), func(t *testing.T) {
					directCtx := opensearchapi.WithMGetFanOut(opensearchapi.WithMGetDriver(ctx, opensearchapi.MGetDriverDirect), fo.fanOut)
					got, err := client.Doc.MGet(directCtx, req)
					require.NoError(t, err)

					require.Equal(t, want.Inspect().Response.StatusCode, got.Inspect().Response.StatusCode)
					var gotRaw struct {
						Docs []json.RawMessage `json:"docs"`
					}
					require.NoError(t, json.Unmarshal(got.Inspect().Response.RawBody(), &gotRaw))
					require.Len(t, gotRaw.Docs, len(wantRaw.Docs))
					for i := range wantRaw.Docs {
						require.JSONEq(t, string(wantRaw.Docs[i]), string(gotRaw.Docs[i]), "document %d (%q)", i, ops[i].ID)
					}

					for i := range indexed {
						doc, err := got.Docs[i].GetResult()
						require.NoError(t, err)
						require.True(t, doc.Found, "unrefreshed document %q is found by a realtime read", doc.ID)
					}

					done := recorder.last(t)
					t.Logf("direct mget, %q, over %v: %+v", fo.fanOut, placement, done)
					require.Equal(t, len(ops), done.Docs)
					require.Equal(t, 1, done.CoordinatorDocs, "only the document in an unknown index goes through a coordinator")
					require.Zero(t, done.FailedDocs)
					require.False(t, done.Resent)
					require.Equal(t, fo.wantNodes, done.Nodes, "the nodes the mget reaches")
				})
			}
		})
	}
}
