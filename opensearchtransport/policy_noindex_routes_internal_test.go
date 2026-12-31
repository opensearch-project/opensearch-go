// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchtransport

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRoutesAsNoIndex pins when a request picks its node as a request with no
// index in its path does: when none of the router's connections is known to
// hold the index's data, counting a connection that awaits a /_cat/shards
// refresh as not holding it, and never when the index has a fan-out override.
func TestRoutesAsNoIndex(t *testing.T) {
	t.Parallel()

	holderPlacement := map[string]*indexShardPlacement{
		"logs-1": {Nodes: map[string]*shardNodeInfo{"n1": {Primaries: 1}}},
	}

	tests := []struct {
		name      string
		index     string
		placement map[string]*indexShardPlacement
		overrides map[string]int
		stale     []string // connections awaiting a /_cat/shards refresh
		want      bool
	}{
		{name: "no placement", index: "my-alias", want: true},
		{name: "connected holder", index: "logs-1", placement: holderPlacement, want: false},
		{
			name:      "holder awaits a cat refresh",
			index:     "logs-1",
			placement: holderPlacement,
			stale:     []string{"n1"},
			want:      true,
		},
		{
			name:  "holders not connected",
			index: "gone-1",
			placement: map[string]*indexShardPlacement{
				"gone-1": {Nodes: map[string]*shardNodeInfo{"x1": {Primaries: 1}}},
			},
			want: true,
		},
		{name: "override with no placement", index: "my-alias", overrides: map[string]int{"my-alias": 2}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conns := []*Connection{newTestConn(t, "n1"), newTestConn(t, "n2")}
			for _, c := range conns {
				for _, name := range tt.stale {
					if c.Name == name {
						require.NoError(t, c.setNeedsCatUpdate())
					}
				}
			}

			cache := newIndexCache(indexCacheConfig{overrides: tt.overrides})
			entry := cache.register(tt.index)
			if tt.placement != nil {
				cache.updateFromDiscovery(tt.placement, len(conns), time.Now())
			}

			require.Equal(t, tt.want, cache.routesAsNoIndex(entry, tt.index, conns))
		})
	}
}

// TestEvalAsNoIndexWithNoConnections returns an empty hop, which the caller
// reads as no route, when there is no connection to pick from.
func TestEvalAsNoIndexWithNoConnections(t *testing.T) {
	t.Parallel()

	cache := newIndexCache(indexCacheConfig{})
	r := noIndexRouter{cache: cache, costs: &shardCostForReads, poolName: poolSearch}

	hop := evalAsNoIndex(t.Context(), r, nil, cache.register("my-alias"), "my-alias", "", "", "", 0, nil)

	require.Equal(t, NextHop{}, hop)
}
