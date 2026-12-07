// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// TestBulkIndexerHoldsBackOnlyTheSlowNode runs the bulk client against a
// fakeOpenSearch with one node four times slower than the other two, in a synctest
// bubble, so that the fake's sleeps and the bulk client's clock are virtual and a
// slow machine changes nothing but how long the test takes. Documents spread over
// every shard, so the slow node bounds what the job writes, as it would against a
// real cluster; what the hold windows decide is where the documents the job has
// taken wait. The slow node's write threads stay busy, a document waits for its
// node's short queue and not for MaxMemoryBytes to drain, and the fast nodes'
// buffers do not queue, so a document bound for a fast node does not wait behind
// the slow one's.
func TestBulkIndexerHoldsBackOnlyTheSlowNode(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const (
			nodes, threads = 3, 6
			slowdown       = 4
			warmup         = 6 * time.Second
			measure        = 2 * time.Second
		)
		cluster := newFakeOpenSearch(fakeOSConfig{
			Nodes:      nodes,
			Processors: threads,
			Pools:      map[string]fakePoolConfig{poolNameWrite: {Type: fakePoolFixed, Size: threads, Queue: 50}},
			Indices:    map[string]int{"idx": 48},
			Fixed:      time.Millisecond, PerByte: time.Second / (10 << 20), Jitter: time.Millisecond,
			Slowdown: []float64{slowdown},
		})
		client := cluster.client(t)

		bi, err := NewBulkIndexer(BulkIndexerConfig{Client: client, FlushBytes: 256 << 10, FlushInterval: time.Second})
		require.NoError(t, err)
		lat := &latencies{}
		added := steadyLoad(t, bi, lat, 1024)

		time.Sleep(warmup)
		before := map[string]BulkTargetStats{}
		for _, ts := range bi.GetTargetStats(nil) {
			before[ts.Name] = ts
		}
		cluster.reset()
		lat.reset()
		start := time.Now()
		time.Sleep(measure)
		elapsed := time.Since(start)
		truth := cluster.truth()
		targets := bi.GetTargetStats(nil)
		maxMemory := bi.Stats().MaxMemoryBytes
		_, p99, acked := lat.percentiles()

		// A bubble ends only when every goroutine in it has, so the bulk client is
		// closed here and not left to a cleanup.
		n := added()
		require.NoError(t, bi.Close(t.Context()))
		require.EqualValues(t, n, bi.Stats().NumIndexed)

		for _, node := range truth {
			require.Zero(t, node.PoolRejects+node.BreakerRejects+node.ItemRejects, "%q: no 429s", node.Name)
		}
		slow := truth[0]
		require.Equal(t, "n0", slow.Name)
		require.Greater(t, float64(slow.Busy)/float64(elapsed)/threads, 0.9, "the slow node is never starved")

		// Without the hold windows the slow node would hold most of MaxMemoryBytes,
		// and a document taken for it would wait about as long as the node takes to
		// drain that.
		rate := float64(slow.IndexedBytes) / elapsed.Seconds()
		drain := time.Duration(float64(maxMemory) / rate * float64(time.Second))
		t.Logf("Add to OnSuccess p99 %s over %d docs; the slow node drains MaxMemoryBytes in %s", p99, acked, drain)
		require.NotZero(t, acked)
		require.Less(t, p99, drain/10, "a document waits for its node's short queue, not for MaxMemoryBytes")

		sojourn := map[string]time.Duration{}
		for _, ts := range targets {
			b := before[ts.Name]
			reqs := max(ts.NumRequests-b.NumRequests, 1)
			sojourn[ts.Name] = (ts.SojournDuration - b.SojournDuration) / time.Duration(reqs) //nolint:gosec // a request count fits int64
			t.Logf("%q: hold window %d KiB, held %d KiB, sojourn %s", ts.Name, ts.HoldWindow>>10, ts.HeldBytes>>10, sojourn[ts.Name])
		}
		for _, fast := range []string{"n1", "n2"} {
			require.Less(t, sojourn[fast], sojourn["n0"]/10, "%q: its buffers do not queue behind the slow node's", fast)
		}
	})
}
