// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchtransport

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
	nodes atomic.Pointer[string]
}

const flakyNodePath = "/_flaky/ping"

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

			send := func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, flakyNodePath, nil)
				require.NoError(t, err)
				if res, err := tp.Request(req); err == nil {
					res.Body.Close()
				}
			}
			// requireServing sends requests until every node has served some.
			requireServing := func(msg string) {
				t.Helper()
				a0, b0 := a.hits.Load(), b.hits.Load()
				require.Eventually(t, func() bool {
					send()
					return a.hits.Load()-a0 >= 5 && b.hits.Load()-b0 >= 5
				}, 10*time.Second, time.Millisecond, msg)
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
