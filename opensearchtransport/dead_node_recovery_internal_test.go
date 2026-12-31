// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchtransport

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// flakyNode is a fake OpenSearch node that can be taken down, which resets
// every connection, and brought back.
type flakyNode struct {
	srv   *httptest.Server
	down  atomic.Bool
	hits  atomic.Int64 // requests to flakyNodePath served
	srch  atomic.Int64 // requests to flakyNodeSearchPath served
	nodes atomic.Pointer[string]
}

const (
	flakyNodePath       = "/_flaky/ping"
	flakyNodeSearchPath = "/flaky-index/_search"
)

func newFlakyNode(t *testing.T, name string) *flakyNode {
	t.Helper()
	n := &flakyNode{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.down.Load() {
			if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
				c.Close()
			}
			return
		}
		body := `{}`
		switch r.URL.Path {
		case "/":
			body = `{"name":"` + name + `","cluster_name":"c","version":{"number":"3.0.0","distribution":"opensearch"}}`
		case "/_nodes/http":
			body = *n.nodes.Load()
		case flakyNodePath:
			n.hits.Add(1)
		case flakyNodeSearchPath:
			n.srch.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *flakyNode) url(t *testing.T) *url.URL {
	t.Helper()
	u, err := url.Parse(n.srv.URL)
	require.NoError(t, err)
	return u
}

// TestDeadNodeRecoversWithoutDiscovery takes nodes down and brings them back
// with periodic discovery disabled, so nothing but the client's own health
// checks can return a dead node to rotation.
func TestDeadNodeRecoversWithoutDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		router   bool
		discover bool // one DiscoverNodes call, as opensearch.NewClient makes on start
		allDown  bool // take both nodes down, not only b
	}{
		{name: "seeds with router", router: true},
		{name: "seeds with router, every node down", router: true, allDown: true},
		{name: "seeds without router"},
		{name: "discovered once with router", router: true, discover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newFlakyNode(t, "a"), newFlakyNode(t, "b")
			const node = `{"name":%q,"roles":["data","ingest","cluster_manager"],"http":{"publish_address":%q}}`
			nodes := `{"_nodes":{"total":2,"successful":2,"failed":0},"cluster_name":"c","nodes":{` +
				`"ida":` + fmt.Sprintf(node, "a", strings.TrimPrefix(a.srv.URL, "http://")) +
				`,"idb":` + fmt.Sprintf(node, "b", strings.TrimPrefix(b.srv.URL, "http://")) + `}}`
			a.nodes.Store(&nodes)
			b.nodes.Store(&nodes)

			tp, err := New(Config{
				URLs:                    []*url.URL{a.url(t), b.url(t)},
				DiscoverNodesInterval:   -1,
				ResurrectTimeoutInitial: 50 * time.Millisecond,
				ResurrectTimeoutMax:     100 * time.Millisecond,
				MinimumResurrectTimeout: 10 * time.Millisecond,
				HealthCheckTimeout:      time.Second,
				lookupEnv: func(k string) (string, bool) {
					if k == envRouter && !tc.router {
						return "false", true
					}
					return "", false
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = tp.Close() })

			if tc.discover {
				require.NoError(t, tp.DiscoverNodes(t.Context()))
			}

			sendPath := func(path string) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
				require.NoError(t, err)
				if res, err := tp.Request(req); err == nil {
					res.Body.Close()
				}
			}
			send := func() { sendPath(flakyNodePath) }
			// requireServing sends requests until every node has served some.
			requireServing := func(msg string) {
				t.Helper()
				a0, b0 := a.hits.Load(), b.hits.Load()
				require.Eventually(t, func() bool {
					send()
					return a.hits.Load()-a0 >= 5 && b.hits.Load()-b0 >= 5
				}, 10*time.Second, time.Millisecond, msg)

				// An index request goes through a scoring poolRouter.
				s0 := a.srch.Load() + b.srch.Load()
				require.Eventually(t, func() bool {
					sendPath(flakyNodeSearchPath)
					return a.srch.Load()+b.srch.Load()-s0 >= 5
				}, 10*time.Second, time.Millisecond, msg+": index requests must be served")

				// After discovery the router's policy pools hold the nodes, and
				// the search router has to score them, not pass every request
				// through from its inner policy because its sorted snapshot is
				// still the empty one from when they were all dead.
				if tc.discover {
					require.Eventually(t, func() bool {
						for _, conns := range searchRouterConns(tp.router) {
							if len(conns) == 2 {
								return true
							}
						}
						return false
					}, 10*time.Second, 10*time.Millisecond, msg+": the search router must score both nodes")
				}
			}
			pool, ok := tp.mu.connectionPool.(*multiServerPool)
			require.True(t, ok)
			requireDead := func(n *flakyNode) {
				t.Helper()
				require.Eventually(t, func() bool {
					send()
					for _, c := range pool.connections() {
						if c.URLString == n.srv.URL {
							return c.loadConnState().lifecycle().has(lcDead) && !c.deadSinceIsZero()
						}
					}
					return false
				}, 10*time.Second, time.Millisecond, "node must be marked dead during the outage")
			}

			requireServing("both nodes must serve requests before the outage")

			// Twice, since a node whose state was only partly restored could
			// survive the first outage and not the second.
			for range 2 {
				b.down.Store(true)
				a.down.Store(tc.allDown)
				requireDead(b)
				if tc.allDown {
					requireDead(a)
				}

				a.down.Store(false)
				b.down.Store(false)
				requireServing("a recovered node must serve requests again")

				// No connection may be listed twice or in both lists.
				require.Eventually(t, func() bool {
					pool.mu.RLock()
					defer pool.mu.RUnlock()
					return len(pool.mu.ready) == 2 && len(pool.mu.dead) == 0
				}, 10*time.Second, 10*time.Millisecond, "the allConns pool must hold each connection once, as ready")
			}
		})
	}
}

// TestRoutedOutcomeIgnoresRemovedConnection checks that a request finishing on
// a connection discovery has removed does not put it back into the pool.
func TestRoutedOutcomeIgnoresRemovedConnection(t *testing.T) {
	a, b, gone := newFlakyNode(t, "a"), newFlakyNode(t, "b"), newFlakyNode(t, "gone")
	tp, err := New(Config{
		URLs:                  []*url.URL{a.url(t), b.url(t)},
		DiscoverNodesInterval: -1,
		lookupEnv:             func(string) (string, bool) { return "", false },
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tp.Close() })

	removed := &Connection{URL: gone.url(t), URLString: gone.srv.URL}
	removed.weight.Store(1)
	removed.state.Store(int64(newConnState(lcActive)))

	require.NoError(t, tp.reportRoutedFailure(removed))
	require.True(t, removed.loadConnState().lifecycle().has(lcDead), "the router still marks it dead")
	tp.reportRoutedSuccess(removed)

	pool, ok := tp.mu.connectionPool.(*multiServerPool)
	require.True(t, ok)
	require.NotContains(t, pool.connections(), removed)
}

// searchRouterConns returns the sorted connection snapshot of every search
// poolRouter in the policy tree.
func searchRouterConns(p any) [][]*Connection {
	var out [][]*Connection
	if r, ok := p.(*poolRouter); ok && r.poolName == poolSearch {
		r.mu.RLock()
		out = append(out, r.mu.sortedConns)
		r.mu.RUnlock()
	}
	if w, ok := p.(policyTreeWalker); ok {
		for _, c := range w.childPolicies() {
			out = append(out, searchRouterConns(c)...)
		}
	}
	return out
}

func okHealthCheck(calls *atomic.Int64) HealthCheckFunc {
	return func(context.Context, *Connection, *url.URL) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}
}

func deadTestConn() *Connection {
	conn := &Connection{URL: &url.URL{Scheme: "http", Host: "node1"}, URLString: "http://node1"}
	conn.weight.Store(1)
	conn.state.Store(int64(newConnState(lcDead)))
	conn.failures.Store(1)
	conn.mu.Lock()
	conn.storeDeadSince(time.Now().UTC())
	conn.mu.Unlock()
	return conn
}

func newResurrectTestPool(hc HealthCheckFunc, dead ...*Connection) *multiServerPool {
	pool := &multiServerPool{
		name:                         "test",
		resurrectTimeoutFactorCutoff: defaultResurrectTimeoutFactorCutoff,
		jitterScale:                  defaultJitterScale,
	}
	pool.mu.healthCheck = hc
	pool.mu.ready = []*Connection{}
	pool.mu.dead = dead
	return pool
}

// TestOnResurrectedGetsPoolHealthCheck checks that the router sync after a
// resurrection uses the check of the pool that resurrected the connection,
// not always the configured one: discovery swaps the allConns pool's check
// for DefaultHealthCheck and passes that to router.CheckDead too.
func TestOnResurrectedGetsPoolHealthCheck(t *testing.T) {
	var poolChecks atomic.Int64
	conn := deadTestConn()
	pool := newResurrectTestPool(okHealthCheck(&poolChecks), conn)

	got := make(chan HealthCheckFunc, 1)
	pool.mu.onResurrected = func(hc HealthCheckFunc) { got <- hc }

	pool.scheduleResurrect(t.Context(), conn)

	var hc HealthCheckFunc
	select {
	case hc = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("onResurrected was not called")
	}
	require.NotNil(t, hc)
	before := poolChecks.Load()
	res, err := hc(t.Context(), conn, conn.URL)
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, before+1, poolChecks.Load(), "onResurrected must get the pool's own health check")
}

// TestPromoteFromOverloadedResumesResurrection checks that a dead connection
// whose resurrection loop stopped because it was overload-demoted is health
// checked again once the overload clears, with no discovery to rescue it.
func TestPromoteFromOverloadedResumesResurrection(t *testing.T) {
	var checks atomic.Int64
	conn := deadTestConn()
	conn.setLifecycleBit(lcOverloaded)
	pool := newResurrectTestPool(okHealthCheck(&checks), conn)

	// The loop that was running when the node got overloaded exits on its
	// first attempt and leaves the connection dead.
	pool.scheduleResurrect(t.Context(), conn)
	require.Eventually(t, func() bool {
		conn.mu.RLock()
		defer conn.mu.RUnlock()
		return conn.mu.checkStartedAt.IsZero()
	}, 5*time.Second, time.Millisecond, "the resurrection loop must stop on an overloaded connection")
	require.Zero(t, checks.Load())

	pool.promoteFromOverloaded(conn)

	require.Eventually(t, func() bool {
		pool.mu.RLock()
		defer pool.mu.RUnlock()
		return len(pool.mu.ready) == 1 && len(pool.mu.dead) == 0
	}, 5*time.Second, 10*time.Millisecond, "the connection must be health checked and resurrected")
	require.Positive(t, checks.Load())
}

// TestCheckDeadDoesNotListConnectionTwice runs checkDead concurrently, as the
// allConns pool's resurrection loops and discovery do through the router, on a
// connection that another pool has already resurrected. Each call works from
// its own snapshot of the dead list, and only one may move it to ready.
func TestCheckDeadDoesNotListConnectionTwice(t *testing.T) {
	var checks atomic.Int64
	hc := okHealthCheck(&checks)

	t.Run("fast path", func(t *testing.T) {
		for range 50 {
			conn := deadTestConn()
			pool := newResurrectTestPool(hc, conn)
			conn.mu.Lock()
			conn.markAsReadyWithLock() // resurrected by the allConns pool
			conn.mu.Unlock()

			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					<-start
					require.NoError(t, pool.checkDead(t.Context(), hc))
				})
			}
			close(start)
			wg.Wait()

			pool.mu.RLock()
			ready, dead := len(pool.mu.ready), len(pool.mu.dead)
			pool.mu.RUnlock()
			require.Equal(t, 1, ready, "the connection must be listed once")
			require.Zero(t, dead)
		}
	})

	t.Run("health check path", func(t *testing.T) {
		conn := deadTestConn()
		pool := newResurrectTestPool(hc, conn)
		pool.checkDeadOne(t.Context(), conn, hc)
		// A second check from a stale snapshot, after conn left the dead list.
		pool.checkDeadOne(t.Context(), conn, hc)

		pool.mu.RLock()
		defer pool.mu.RUnlock()
		require.Len(t, pool.mu.ready, 1, "the connection must be listed once")
		require.Empty(t, pool.mu.dead)
	})
}
