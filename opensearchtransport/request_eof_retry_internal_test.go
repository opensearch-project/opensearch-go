// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchtransport

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// A node can apply a request and then drop the connection before it sends the
// response headers, so RoundTrip returns EOF. Only an operation that is safe to
// repeat is replayed after that, as it is when reading the response body fails.
func TestRetryOnEOFBeforeResponseHeaders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		cfg         Config
		method      string
		path        string
		body        string
		wantApplied int32
		wantErr     bool
	}{
		{
			name:        "a read is replayed",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodPost,
			path:        "/documents/_search",
			body:        `{"query":{"match_all":{}}}`,
			wantApplied: 2,
		},
		{
			name:        "a document get is replayed",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodGet,
			path:        "/idx/_doc/1",
			wantApplied: 2,
		},
		{
			name:        "a GET to an unclassified endpoint is replayed",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodGet,
			path:        "/_plugins/_ism/policies",
			wantApplied: 2,
		},
		{
			name:        "a HEAD to an unclassified endpoint is replayed",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodHead,
			path:        "/_plugins/_security/api/roles",
			wantApplied: 2,
		},
		{
			name:        "a POST to an unclassified endpoint is not replayed",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodPost,
			path:        "/_plugins/_ism/policies",
			body:        `{"policy":{"schema_version":1}}`,
			wantApplied: 1,
			wantErr:     true,
		},
		{
			name:        "a write is not replayed",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodPost,
			path:        "/logs/_doc",
			body:        `{"msg":"hello"}`,
			wantApplied: 1,
			wantErr:     true,
		},
		{
			name:        "a scroll POST is not replayed because the cursor has advanced",
			cfg:         Config{MaxRetries: 1},
			method:      http.MethodPost,
			path:        "/_search/scroll",
			body:        `{"scroll":"1m","scroll_id":"abc"}`,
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
						_ = conn.Close() // drop before any response bytes
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(okJSON))
			}))
			t.Cleanup(srv.Close)

			u, err := url.Parse(srv.URL)
			require.NoError(t, err)

			cfg := tt.cfg
			cfg.URLs = []*url.URL{u}
			cfg.DiscoverNodesInterval = -1
			cfg.NodeStatsInterval = -1
			cfg.HealthCheck = NoOpHealthCheck
			tp, err := New(cfg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tp.Close() })

			var reqBody io.Reader
			if tt.body != "" {
				// A plain reader, so the request has no GetBody and the
				// transport buffers the body itself.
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
			if tt.method == http.MethodHead {
				return // HEAD responses carry no body
			}
			body, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.JSONEq(t, okJSON, string(body))
		})
	}
}

func TestRepeatable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"known read", http.MethodGet, "/_cluster/health", true},
		{"known search POST", http.MethodPost, "/documents/_search", true},
		{"known document get", http.MethodGet, "/idx/_doc/1", true},
		{"known write", http.MethodPost, "/logs/_doc", false},
		{"known scroll GET", http.MethodGet, "/_search/scroll", false},
		{"known scroll POST", http.MethodPost, "/_search/scroll", false},
		{"unclassified GET", http.MethodGet, "/_plugins/_ism/policies", true},
		{"unclassified HEAD", http.MethodHead, "/_plugins/_security/api/roles", true},
		{"unclassified POST", http.MethodPost, "/_plugins/_ism/policies", false},
		{"unclassified DELETE", http.MethodDelete, "/_plugins/_security/api/roles/role1", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, repeatable(tt.method, tt.path))
		})
	}
}
