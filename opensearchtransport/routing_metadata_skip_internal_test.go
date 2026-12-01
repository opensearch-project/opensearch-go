// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchtransport

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v4/opensearchtransport/testutil/mockhttp"
)

const routingMetadataPathPrefix = "/_cluster/state/metadata/"

// Discovery fetches routing metadata only for indexes the client has a cache
// slot for. The refresh keeps metadata only in existing slots, so fetching an
// index without one would discard the result and fetch it again every cycle. A
// client that only searches wildcard patterns has no slot for any concrete
// index, so it fetches nothing. A router composed of several policies can hold
// several caches, and a slot in any of them counts.
func TestRoutingMetadataSkipsIndexesWithoutASlot(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		slotted     [][]string // indexes slotted in each of the router's caches
		wantFetched []string
	}{
		{name: "no slots", slotted: [][]string{nil}},
		{name: "pattern-only client", slotted: [][]string{{"logs-*"}}},
		{name: "one index in use", slotted: [][]string{{"used"}}, wantFetched: []string{"used"}},
		{name: "index in use by the second cache", slotted: [][]string{{"logs-*"}, {"used"}}, wantFetched: []string{"used"}},
		{name: "index in use by both caches", slotted: [][]string{{"used"}, {"used"}}, wantFetched: []string{"used"}},
	}
	shardBody := catShardsBody(t, []string{"used", "unused-1", "unused-2"})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var requested []string
			tr, _, conn := newInternalReqTransport(t, nil, nil,
				mockhttp.NewRoundTripFunc(t, func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/_cat/shards" {
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(shardBody))}, nil
					}

					require.True(t, strings.HasPrefix(req.URL.Path, routingMetadataPathPrefix), "unexpected request %q", req.URL.Path)
					batch := strings.Split(strings.TrimPrefix(req.URL.Path, routingMetadataPathPrefix), ",")
					requested = append(requested, batch...)
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(routingMetadataBody(t, batch)))}, nil
				}))
			caches := make([]*indexSlotCache, 0, len(tt.slotted))
			policies := make([]Policy, 0, len(tt.slotted))
			for _, names := range tt.slotted {
				cache := newIndexSlotCache(indexSlotCacheConfig{})
				for _, name := range names {
					cache.getOrCreate(name)
				}
				caches = append(caches, cache)
				policies = append(policies, wrapWithRouter(NewNullPolicy(), cache, &shardCostForReads, poolSearch, nil))
			}
			tr.router = NewRouter(policies...)
			tr.seedFallbackPool = testPool([]*Connection{conn})

			for range 2 {
				tr.fetchAndUpdateShardPlacement(t.Context())
			}

			require.ElementsMatch(t, tt.wantFetched, requested, "each slotted index is fetched once; others never")
			for i, cache := range caches {
				for _, name := range tt.wantFetched {
					if slot := cache.slotFor(name); slot != nil {
						sm := slot.shardMap.Load()
						require.NotNil(t, sm, "cache %d must receive the shard map for %q", i, name)
						require.Equal(t, 1, sm.RoutingNumShards, "cache %d must receive routing_num_shards for %q", i, name)
					}
				}
			}
		})
	}
}

// catShardsBody is a /_cat/shards JSON response placing one started primary of
// each index on node1.
func catShardsBody(t *testing.T, indexes []string) []byte {
	t.Helper()

	shards := make([]catShardsEntry, 0, len(indexes))
	for _, index := range indexes {
		shards = append(shards, catShardsEntry{
			Index: index, Shard: "0", PriRep: shardTypePrimary, State: shardStateStarted, Node: "node1",
		})
	}
	body, err := json.Marshal(shards)
	require.NoError(t, err)

	return body
}

// routingMetadataBody is a _cluster/state/metadata response giving each index
// one primary shard and routing_num_shards of 1.
func routingMetadataBody(t *testing.T, indexes []string) []byte {
	t.Helper()

	var b strings.Builder
	b.WriteString(`{"metadata":{"indices":{`)
	for i, index := range indexes {
		if i > 0 {
			b.WriteByte(',')
		}
		name, err := json.Marshal(index)
		require.NoError(t, err)
		fmt.Fprintf(&b, `%s:{"routing_num_shards":1,"settings":{"index":{"number_of_shards":"1"}}}`, name)
	}
	b.WriteString(`}}}`)

	return []byte(b.String())
}
