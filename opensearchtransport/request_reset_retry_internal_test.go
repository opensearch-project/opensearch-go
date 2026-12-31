// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchtransport

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// A node can apply a request and then reset the connection before sending the
// response headers. Only an operation that is safe to repeat is replayed; a
// write or scroll goes back to the caller.
func TestRetryOnResetBeforeResponseHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		method      string
		path        string
		body        string
		wantApplied int32
		wantErr     bool
	}{
		{
			name:        "a search is replayed",
			method:      http.MethodPost,
			path:        "/documents/_search",
			body:        `{"query":{"match_all":{}}}`,
			wantApplied: 2,
		},
		{
			name:        "a document get is replayed",
			method:      http.MethodGet,
			path:        "/idx/_doc/1",
			wantApplied: 2,
		},
		{
			name:        "a document write is not replayed",
			method:      http.MethodPost,
			path:        "/logs/_doc",
			body:        `{"msg":"hello"}`,
			wantApplied: 1,
			wantErr:     true,
		},
		{
			name:        "a scroll POST is not replayed",
			method:      http.MethodPost,
			path:        "/_search/scroll",
			body:        `{"scroll":"1m","scroll_id":"abc"}`,
			wantApplied: 1,
			wantErr:     true,
		},
		{
			name:        "a bulk write is not replayed",
			method:      http.MethodPost,
			path:        "/_bulk",
			body:        "{\"index\":{\"_index\":\"logs\"}}\n{\"a\":1}\n",
			wantApplied: 1,
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var applied atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if applied.Add(1) == 1 {
					if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
						if tcp, ok := conn.(*net.TCPConn); ok {
							_ = tcp.SetLinger(0) // send RST instead of FIN
						}
						_ = conn.Close()
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(okJSON))
			}))
			t.Cleanup(srv.Close)

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			cfg := Config{
				URLs:                  []*url.URL{u},
				MaxRetries:            1,
				DiscoverNodesInterval: -1,
				NodeStatsInterval:     -1,
				HealthCheck:           NoOpHealthCheck,
			}
			tp, err := New(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tp.Close() })

			var reqBody io.Reader
			if tt.body != "" {
				reqBody = io.MultiReader(strings.NewReader(tt.body))
			}
			req, err := http.NewRequest(tt.method, tt.path, reqBody)
			require.NoError(t, err)

			res, err := tp.Request(req)
			if res != nil {
				defer res.Body.Close()
			}
			require.Equal(t, tt.wantApplied, applied.Load())
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.JSONEq(t, okJSON, string(body))
		})
	}
}

// A dial failure proves the request never reached the node, so a write can
// still be retried on another node.
func TestRetryWriteOnDialFailure(t *testing.T) {
	t.Parallel()

	refused := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	refusedURL, err := url.Parse(refused.URL)
	require.NoError(t, err)
	refused.Close()

	var applied atomic.Int32
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		applied.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okJSON))
	}))
	t.Cleanup(healthy.Close)
	healthyURL, err := url.Parse(healthy.URL)
	require.NoError(t, err)

	tp, err := New(Config{
		URLs:                  []*url.URL{refusedURL, healthyURL},
		MaxRetries:            1,
		DiscoverNodesInterval: -1,
		NodeStatsInterval:     -1,
		HealthCheck:           NoOpHealthCheck,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tp.Close() })

	req, err := http.NewRequest(http.MethodPost, "/logs/_doc", strings.NewReader(`{"msg":"hello"}`))
	require.NoError(t, err)
	res, err := tp.Request(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, int32(1), applied.Load())
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	require.JSONEq(t, okJSON, string(body))
}
