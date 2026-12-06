// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build integration && (core || opensearchutil)

package opensearchutil_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi/testutil"
	transporttestutil "github.com/opensearch-project/opensearch-go/v5/opensearchtransport/testutil"
	"github.com/opensearch-project/opensearch-go/v5/opensearchutil"
)

// slowBulk is an http.RoundTripper that holds every _bulk response, after the
// server has answered, for a time drawn uniformly from [0, maxDelay), as a network
// whose latency varies would, and records how many _bulk requests are out to each
// host at once. Requests that take different times keep the bulk client from
// sending them in lockstep, as a fixed delay would.
type slowBulk struct {
	next     http.RoundTripper
	maxDelay time.Duration

	mu   sync.Mutex
	out  map[string]int
	peak map[string]int
}

func (s *slowBulk) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/_bulk") {
		return s.next.RoundTrip(req)
	}

	host := req.URL.Host
	s.mu.Lock()
	s.out[host]++
	s.peak[host] = max(s.peak[host], s.out[host])
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.out[host]--
		s.mu.Unlock()
	}()

	resp, err := s.next.RoundTrip(req)

	delay := rand.N(s.maxDelay)
	select {
	case <-time.After(delay):
	case <-req.Context().Done():
	}

	return resp, err
}

// maxPeak is the most _bulk requests that were out to one host at once.
func (s *slowBulk) maxPeak() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	most := 0
	for _, n := range s.peak {
		most = max(most, n)
	}

	return most
}

// TestBulkIndexerSendsShardsToANodeInParallel_Integration writes to an index with
// more shards on a node than the client has CPUs, over a network slow enough that
// requests overlap: each _bulk response is held up to 100ms, 50ms on average. A
// request out waits on the network and the node, not on a CPU
// here, so the bulk client must not hold a node to the local CPU count: it sends
// each ready shard as its own request, and more than GOMAXPROCS of them are out
// to a node at once. The throughput is logged, to follow it from run to run; the
// test does not judge it, since it depends on the machine.
func TestBulkIndexerSendsShardsToANodeInParallel_Integration(t *testing.T) {
	cfg := testutil.ClientConfig(t)
	next := cfg.Client.Transport
	if next == nil {
		next = http.DefaultTransport.(*http.Transport).Clone()
	}
	slow := &slowBulk{next: next, maxDelay: 100 * time.Millisecond, out: map[string]int{}, peak: map[string]int{}}
	cfg.Client.Transport = slow
	client, err := opensearchapi.NewClient(*cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	// Enough shards that every node holds more of them than the client has CPUs.
	nodes, err := client.Cat.Nodes(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, nodes.Records)
	cpus := runtime.GOMAXPROCS(0)
	numShards := len(nodes.Records) * (2*cpus + 4)

	index := transporttestutil.MustUniqueString(t, "bulk-parallel")
	createShardTestIndex(t, ctx, client, index,
		fmt.Sprintf(`{"index":{"number_of_shards":%d,"number_of_replicas":0}}`, numShards))

	numDocs := 400 * numShards
	docIDs := docKeys(numDocs)
	awaitPlaced(t, ctx, client, index, docIDs)

	bi, err := opensearchutil.NewBulkIndexer(opensearchutil.BulkIndexerConfig{
		Client:        client,
		FlushBytes:    64 << 10,
		FlushInterval: time.Second,
	})
	require.NoError(t, err)

	doc := `{"f":"` + strings.Repeat("x", 1024) + `"}`
	start := time.Now()

	const producers = 64
	var wg sync.WaitGroup
	for p := range producers {
		wg.Go(func() {
			for i := p; i < numDocs; i += producers {
				if err := bi.Add(ctx, opensearchutil.BulkIndexerItem{
					Index: index, Action: "index", DocumentID: docIDs[i], Body: strings.NewReader(doc),
				}); err != nil {
					t.Errorf("Add %d: %v", i, err)

					return
				}
			}
		})
	}
	wg.Wait()
	require.NoError(t, bi.Close(ctx))
	elapsed := time.Since(start)

	stats := bi.Stats()
	require.EqualValues(t, numDocs, stats.NumIndexed)
	require.Zero(t, stats.NumFailed)

	peak := slow.maxPeak()
	t.Logf("nodes=%d shards=%d GOMAXPROCS=%d peak _bulk in flight to one node=%d requests=%d elapsed=%s docs/s=%.0f MiB/s=%.1f",
		len(nodes.Records), numShards, cpus, peak, stats.NumRequests, elapsed.Round(time.Millisecond),
		float64(numDocs)/elapsed.Seconds(), float64(stats.ItemBytes)/elapsed.Seconds()/(1<<20))

	require.Greater(t, peak, cpus,
		"a node with more ready shards than the client has CPUs is sent more requests at once than it has CPUs")
}
