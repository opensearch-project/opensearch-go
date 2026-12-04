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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v5/opensearchtransport/testutil/mockhttp"
)

// TestProbeUnprovenConnection covers the background health check a
// singleServerPool's node gets, since the pool has no resurrection of its own.
func TestProbeUnprovenConnection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// conn builds the connection to probe; seed and an already running
		// check are set here.
		conn func(u *url.URL) *Connection
		// answers is set when the node answers its health check.
		answers      bool
		wantProbed   bool
		wantViable   bool
		wantChecking bool
	}{
		{
			name:       "unproven node that answers becomes viable",
			conn:       unprovenConnection,
			answers:    true,
			wantProbed: true,
			wantViable: true,
		},
		{
			name:       "unproven node that never answers stays unproven",
			conn:       unprovenConnection,
			wantProbed: true,
		},
		{
			name: "seed is not probed",
			conn: func(u *url.URL) *Connection {
				conn := unprovenConnection(u)
				conn.seed = true
				return conn
			},
			answers:    true,
			wantViable: true,
		},
		{
			name: "node with a check running is not probed again",
			conn: func(u *url.URL) *Connection {
				conn := unprovenConnection(u)
				conn.mu.checkStartedAt = time.Now().UTC()
				conn.setLifecycleBit(lcHealthChecking)
				return conn
			},
			answers:      true,
			wantChecking: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int64
			tr := &Transport{
				ctx:                         t.Context(),
				healthCheckTimeout:          100 * time.Millisecond,
				discoveryHealthCheckRetries: 2,
				transport: mockhttp.NewRoundTripFunc(t, func(*http.Request) (*http.Response, error) {
					requests.Add(1)
					if !tt.answers {
						return nil, &mockNetError{error: http.ErrServerClosed}
					}
					return &http.Response{StatusCode: http.StatusOK, Body: validHealthCheckBody()}, nil
				}),
			}

			u, err := url.Parse("http://127.0.0.1:9200")
			require.NoError(t, err)
			conn := tt.conn(u)

			tr.probeUnprovenConnection(conn)

			// The probe's goroutine is done once it has cleared the running check.
			if tt.wantProbed {
				require.Eventually(t, func() bool {
					conn.mu.RLock()
					defer conn.mu.RUnlock()
					return conn.mu.checkStartedAt.IsZero()
				}, 5*time.Second, 10*time.Millisecond)
			}

			require.Equal(t, tt.wantProbed, requests.Load() > 0)
			require.Equal(t, tt.wantViable, conn.availableForRouting())
			require.Equal(t, tt.wantChecking, conn.loadConnState().lifecycle().has(lcHealthChecking))
		})
	}

	t.Run("nil connection is ignored", func(t *testing.T) {
		t.Parallel()

		(&Transport{}).probeUnprovenConnection(nil)
	})
}

// unprovenConnection returns a discovered connection in the state a
// singleServerPool holds it in: active, but never proven reachable.
func unprovenConnection(u *url.URL) *Connection {
	conn := &Connection{URL: u, URLString: u.String()}
	conn.setLifecycleBit(lcActive)
	return conn
}

// TestDiscoverNodesProbeOutlivesCallerContext checks that the background check of
// a singleServerPool's discovered node runs on the transport's context: canceling
// the context passed to DiscoverNodes after it returns does not stop the check,
// so a node that fails its first check still becomes routable once it answers.
func TestDiscoverNodesProbeOutlivesCallerContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		cancelCaller bool
	}{
		{name: "caller context kept"},
		{name: "caller context canceled after DiscoverNodes returns", cancelCaller: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var nodeUp atomic.Bool
			var nodeChecks atomic.Int64
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				nodeChecks.Add(1)
				if !nodeUp.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(validOpenSearchRootResponse()))
			}))
			t.Cleanup(node.Close)

			// The seed reports a single node at another address, as a load
			// balancer in front of one node would.
			nodesBody := fmt.Sprintf(`{"_nodes":{"total":1,"successful":1,"failed":0},"cluster_name":"c",`+
				`"nodes":{"n1":{"name":"n1","host":"127.0.0.1","ip":"127.0.0.1","roles":["data"],"http":{"publish_address":%q}}}}`,
				node.Listener.Addr().String())
			seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/":
					_, _ = w.Write([]byte(validOpenSearchRootResponse()))
				case "/_nodes/http":
					_, _ = w.Write([]byte(nodesBody))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(seed.Close)

			seedURL, err := url.Parse(seed.URL)
			require.NoError(t, err)
			tr, err := New(Config{
				URLs:                        []*url.URL{seedURL},
				DiscoverNodesInterval:       -1, // no periodic discovery to start a fresh check
				HealthCheckTimeout:          time.Second,
				DiscoveryHealthCheckRetries: 5,
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, tr.Close()) })

			callerCtx, cancelCaller := context.WithCancel(t.Context())
			t.Cleanup(cancelCaller)
			require.NoError(t, tr.DiscoverNodes(callerCtx))

			tr.mu.RLock()
			pool, ok := tr.mu.connectionPool.(*singleServerPool)
			tr.mu.RUnlock()
			require.True(t, ok, "discovering one node must leave a singleServerPool")
			conn := pool.connection
			require.Equal(t, node.Listener.Addr().String(), conn.URL.Host)

			// The first check has failed and the probe is waiting to retry.
			require.Eventually(t, func() bool { return nodeChecks.Load() >= 1 }, 5*time.Second, 10*time.Millisecond)
			require.False(t, conn.availableForRouting())

			if tt.cancelCaller {
				cancelCaller()
			}
			nodeUp.Store(true)

			require.Eventually(t, conn.availableForRouting, 5*time.Second, 10*time.Millisecond,
				"discovered node must become routable once it answers")
		})
	}
}
