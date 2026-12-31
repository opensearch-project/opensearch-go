// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchtransport

import (
	"context"
	"sync/atomic"
)

// noIndexRouter is what [evalAsNoIndex] needs from a router: how it scores a
// connection and what cluster state it reads.
type noIndexRouter struct {
	cache             *indexCache
	costs             *shardCostMultiplier
	poolName          string
	scoreFunc         connScoreFunc
	poolInfoReady     *atomic.Bool
	clusterCoord      *clusterCoordLoad
	clusterSearchCwnd *atomic.Int32
	observer          *atomic.Pointer[ConnectionObserver]
}

func (p *poolRouter) asNoIndexRouter() noIndexRouter {
	return noIndexRouter{
		cache:             p.cache,
		costs:             p.shardCosts,
		poolName:          p.poolName,
		scoreFunc:         p.scoreFunc,
		poolInfoReady:     p.poolInfoReady,
		clusterCoord:      p.clusterCoord,
		clusterSearchCwnd: p.clusterSearchCwnd,
		observer:          &p.observer,
	}
}

func (p *IndexRouter) asNoIndexRouter() noIndexRouter {
	return noIndexRouter{
		cache:             p.cache,
		costs:             p.shardCosts,
		poolName:          p.poolName,
		scoreFunc:         p.scoreFunc,
		poolInfoReady:     p.config.poolInfoReady,
		clusterCoord:      p.config.clusterCoord,
		clusterSearchCwnd: p.config.clusterSearchCwnd,
		observer:          &p.observer,
	}
}

func (p *DocRouter) asNoIndexRouter() noIndexRouter {
	return noIndexRouter{
		cache:             p.cache,
		costs:             &shardCostForReads,
		poolName:          p.poolName,
		scoreFunc:         p.scoreFunc,
		poolInfoReady:     p.config.poolInfoReady,
		clusterCoord:      p.config.clusterCoord,
		clusterSearchCwnd: p.config.clusterSearchCwnd,
		observer:          &p.observer,
	}
}

// evalAsNoIndex routes a request whose entry no connection is known to hold
// (see [indexCache.routesAsNoIndex]) as a request with no index in its path
// is routed, by [selectNoIndex], and reports the route with every connection
// as a candidate, since any node may coordinate it. docID is the request's
// document ID, or "" for an index-level request. The NextHop is empty when no
// connection is selected.
func evalAsNoIndex(
	ctx context.Context, r noIndexRouter, conns []*Connection,
	entry *indexEntry, indexName, docID, routingValue, effectiveRoutingKey string,
	targetShard int, missErr error,
) NextHop {
	pir := loadPoolInfoReady(r.poolInfoReady)
	best := selectNoIndex(conns, r.costs, r.poolName, pir, r.scoreFunc, r.clusterCoord, routeAttemptFrom(ctx))

	var mcsr int
	if docID == "" {
		mcsr = noIndexMCSR(r, best, pir)
	}

	if obs := observerFromAtomic(r.observer); obs != nil {
		key := indexName
		if docID != "" {
			key = indexName + "/" + docID
		}
		dispatchRoute(obs, routeEventParams{
			indexName:           indexName,
			key:                 key,
			fanOut:              len(conns),
			totalNodes:          len(conns),
			candidates:          conns,
			best:                best,
			entry:               entry,
			costs:               r.costs,
			poolName:            r.poolName,
			routingValue:        routingValue,
			effectiveRoutingKey: effectiveRoutingKey,
			targetShard:         targetShard,
			err:                 missErr,
			poolInfoReady:       pir,
			adaptiveMCSR:        mcsr,
			scoreFunc:           r.scoreFunc,
		})
	}

	if best == nil {
		return NextHop{}
	}

	return NextHop{Conn: best, PoolName: r.poolName, MaxConcurrentShardRequests: mcsr}
}

// noIndexMCSR is the adaptive max_concurrent_shard_requests for a search
// routed through a coordinator, as the rendezvous path computes it: the
// cluster-wide search cwnd when known, else the selected node's.
func noIndexMCSR(r noIndexRouter, best *Connection, poolInfoReady bool) int {
	if r.poolName != poolSearch || best == nil {
		return 0
	}
	cwnd := loadClusterSearchCwnd(r.clusterSearchCwnd)
	if cwnd <= 0 {
		cwnd = best.loadCwnd(r.poolName, poolInfoReady)
	}
	return computeAdaptiveConcurrency(cwnd, r.cache.adaptiveConcurrency, r.cache.features)
}
