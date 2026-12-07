// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

// TestBulkIndexerAgainstACongestedCluster runs the bulk client over the real
// transport against a fakeOpenSearch whose nodes have a write pool of a few threads
// and a bounded queue, and refuse with a 429 what the queue cannot hold. A node
// indexes a request for a fixed cost plus a cost per byte, so a node serves at most
// its threads' worth of requests at once, and those beyond only wait: throughput
// levels off once every node's threads are busy, whatever the client keeps out.
//
// It logs, for each shard count, NumWorkers and way of refusing, the throughput,
// what the nodes held and how busy their threads were, the 429s, and how the
// client's windows moved. It checks only that every document was indexed and that
// the transport asked for nothing the fake does not serve; the numbers are for
// reading. Each run is in a synctest bubble, so the fake's costs pass on a virtual
// clock and a slow machine changes how long the test takes, not what it measures.
func TestBulkIndexerAgainstACongestedCluster(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("a measurement, not a check")
	}

	const (
		nodes, threads, queue = 3, 6, 50
		docs, docBytes        = 40000, 1024
	)

	tests := []struct {
		shards, numWorkers int
		rejectItems        bool
	}{
		{shards: 48, numWorkers: 0},
		{shards: 48, numWorkers: 6},
		{shards: 48, numWorkers: 18},
		{shards: 48, numWorkers: 48},
		{shards: 192, numWorkers: 0},
		{shards: 192, numWorkers: 6},
		{shards: 192, numWorkers: 18},
		{shards: 192, numWorkers: 48},
		{shards: 192, numWorkers: 0, rejectItems: true},
		{shards: 192, numWorkers: 48, rejectItems: true},
	}

	for _, tt := range tests {
		name := fmt.Sprintf("shards=%d/NumWorkers=%d/itemRejects=%t", tt.shards, tt.numWorkers, tt.rejectItems)
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				cluster := newFakeOpenSearch(fakeOSConfig{
					Nodes:      nodes,
					Processors: threads,
					Pools:      map[string]fakePoolConfig{poolNameWrite: {Type: fakePoolFixed, Size: threads, Queue: queue}},
					Indices:    map[string]int{"idx": tt.shards},
					// 1ms a request, 10 MiB/s a thread, and up to 1ms more.
					Fixed: time.Millisecond, PerByte: time.Second / (10 << 20), Jitter: time.Millisecond,
					RejectItems: tt.rejectItems,
				})
				client := cluster.client(t)

				// A policy that retries what the cluster refused, so every document is
				// indexed in the end, as a production client configures it.
				bi, err := NewBulkIndexer(BulkIndexerConfig{
					Client:        client,
					NumWorkers:    tt.numWorkers,
					FlushBytes:    256 << 10,
					FlushInterval: time.Second,
					RetryPolicy: RetryPolicyFunc(func(attempt int, e *BulkError) (time.Duration, bool) {
						return 5 * time.Millisecond, e.Kind == KindRejected && attempt < 100
					}),
				})
				require.NoError(t, err)

				r := runCongested(t, cluster, bi, docs, docBytes)
				require.Empty(t, cluster.unknownRequests(), "the transport asked for nothing the fake does not serve")

				t.Logf("%q: %.1f MiB/s in %s; per node: outstanding mean %.1f peak %d, threads busy %.0f%% peak %d, "+
					"queue peak %d, queue wait %s/req; 429s: request %d, breaker %d, item %d; "+
					"client: requests %d (%.0f KiB mean), NumRejections %d, byte window min %.3f mean median %.2f; "+
					"transport: stats polls %d, write cwnd %d..%d, overloaded in %d samples",
					name, r.mibps, r.elapsed.Round(time.Millisecond), r.meanOutstanding, r.peakOutstanding,
					100*r.utilization, r.peakActive, r.peakQueue, r.waitPerReq.Round(time.Microsecond),
					r.poolRejects, r.breakerRejects, r.itemRejects,
					r.stats.NumRequests, r.meanReqKiB, r.stats.NumRejections, r.minWindow, r.meanMedianWindow,
					r.statsPolls, r.minCwnd, r.maxCwnd, r.overloadedSamples)
			})
		})
	}
}

// congestedRun is what one bulk run against a fakeOpenSearch measured.
type congestedRun struct {
	stats   BulkIndexerStats
	elapsed time.Duration
	mibps   float64

	meanOutstanding             float64
	peakOutstanding, peakActive int64
	peakQueue                   int64
	utilization                 float64
	waitPerReq                  time.Duration
	poolRejects, breakerRejects int64
	itemRejects                 int64
	meanReqKiB                  float64
	minWindow, meanMedianWindow float64
	// minCwnd and maxCwnd are the narrowest and widest write pool window the
	// transport gave any node, and overloadedSamples how many samples found a node's
	// write pool marked overloaded; statsPolls counts the statistics polls.
	minCwnd, maxCwnd  int
	overloadedSamples int
	statsPolls        int64
}

// runCongested adds docs documents of docBytes each to bi from many goroutines
// while sampling the client's per-node byte window, closes bi, and returns what the
// run measured.
func runCongested(t *testing.T, cluster *fakeOpenSearch, bi BulkIndexer, docs, docBytes int) congestedRun {
	t.Helper()

	body := `{"f":"` + strings.Repeat("x", docBytes) + `"}`
	r := congestedRun{minWindow: 1, meanMedianWindow: 1, minCwnd: 1 << 30}
	router := bi.(*bulkClient).router
	start := time.Now()

	// Sample the narrowest window any node has, and the median node's, through the
	// run.
	sampling, stopSampling := context.WithCancel(t.Context())
	var sampler sync.WaitGroup
	var windowSum float64
	var windowSamples int
	sampler.Go(func() {
		var targets []BulkTargetStats
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-sampling.Done():
				return
			case <-tick.C:
			}
			targets = bi.GetTargetStats(targets)
			for _, ts := range targets {
				r.minWindow = min(r.minWindow, ts.Window)
			}
			for _, n := range router.WriteNodes() {
				pw := n.pool()
				r.minCwnd, r.maxCwnd = min(r.minCwnd, pw.Window), max(r.maxCwnd, pw.Window)
				if pw.Overloaded {
					r.overloadedSamples++
				}
			}
			s := bi.Stats().TargetWindow
			windowSum += s.Median
			windowSamples++
		}
	})

	const producers = 64
	var wg sync.WaitGroup
	for p := range producers {
		wg.Go(func() {
			for i := p; i < docs; i += producers {
				if err := bi.Add(t.Context(), BulkIndexerItem{
					Index: "idx", Action: actionIndex, DocumentID: fmt.Sprint("d", i), Body: strings.NewReader(body),
				}); err != nil {
					t.Errorf("Add %d: %v", i, err)

					return
				}
			}
		})
	}
	wg.Wait()
	require.NoError(t, bi.Close(t.Context()))
	r.elapsed = time.Since(start)
	stopSampling()
	sampler.Wait()
	if windowSamples > 0 {
		r.meanMedianWindow = windowSum / float64(windowSamples)
	}

	r.stats = bi.Stats()
	require.EqualValues(t, docs, r.stats.NumIndexed, "every document is indexed, 429s and all")
	require.Zero(t, r.stats.NumFailed)

	var indexed, requests, busy, wait, completed int64
	var outstandingSum float64
	for _, n := range cluster.truth() {
		indexed += n.IndexedBytes
		requests += n.BulkRequests
		busy += int64(n.Busy)
		wait += int64(n.Wait)
		completed += n.Completed
		outstandingSum += n.MeanOutstanding
		r.peakOutstanding = max(r.peakOutstanding, n.PeakOutstanding)
		r.peakActive = max(r.peakActive, n.PeakActive)
		r.peakQueue = max(r.peakQueue, n.PeakQueue)
		r.poolRejects += n.PoolRejects
		r.breakerRejects += n.BreakerRejects
		r.itemRejects += n.ItemRejects
		r.statsPolls += n.StatsPolls
	}
	threads := cluster.cfg.Pools[poolNameWrite].Size
	r.mibps = float64(indexed) / r.elapsed.Seconds() / (1 << 20)
	r.meanOutstanding = outstandingSum / float64(len(cluster.nodes))
	r.utilization = float64(busy) / float64(r.elapsed) / float64(len(cluster.nodes)*threads)
	if completed > 0 {
		r.waitPerReq = time.Duration(wait / completed)
	}
	if r.stats.NumRequests > 0 {
		r.meanReqKiB = float64(r.stats.RequestBytes) / float64(r.stats.NumRequests) / 1024
	}

	return r
}

// TestBulkIndexerReachesASteadyState runs the bulk client against a fakeOpenSearch
// for a few seconds with producers adding documents as fast as it takes them, then
// measures it over consecutive intervals, resetting the fake's counters before
// each. A node is held to two requests at it for each write thread, which its
// threads and its queue hold, so once the client has settled the queue refuses
// nothing, however many shards are ready: every interval has no 429. And each
// node's hold window keeps what is queued for it in the client short, so a
// document takes a fraction of the time all of MaxMemoryBytes takes to drain from
// Add to OnSuccess, where with only MaxMemoryBytes to hold Add back it took all of
// it. Each interval logs the throughput, how busy the threads were, the queue
// wait and the time from Add to OnSuccess of the documents acknowledged in it.
func TestBulkIndexerReachesASteadyState(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("runs for seconds of virtual time")
	}
	if raceEnabled {
		// The fake cluster does the indexing for real, and the race detector makes
		// that work about ten times slower, which takes the test past the package
		// timeout on a small CI runner. The scheduler it drives is raced in the
		// shorter tests.
		t.Skip("runs real indexing work, which the race detector slows past the test timeout")
	}

	const (
		nodes, threads, queue = 3, 6, 50
		docBytes              = 1024
		warmup                = 3 * time.Second
		interval              = time.Second
		intervals             = 5
	)

	tests := []struct {
		shards, numWorkers int
		// wire is the most time a response spends on the network.
		wire time.Duration
	}{
		{shards: 48, numWorkers: 0},
		{shards: 192, numWorkers: 0},
		{shards: 192, numWorkers: nodes * threads},
		{shards: 192, numWorkers: 0, wire: 20 * time.Millisecond},
	}

	for _, tt := range tests {
		name := fmt.Sprintf("shards=%d/NumWorkers=%d/wire=%s", tt.shards, tt.numWorkers, tt.wire)
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				cluster := newFakeOpenSearch(fakeOSConfig{
					Nodes:      nodes,
					Processors: threads,
					Pools:      map[string]fakePoolConfig{poolNameWrite: {Type: fakePoolFixed, Size: threads, Queue: queue}},
					Indices:    map[string]int{"idx": tt.shards},
					Fixed:      time.Millisecond, PerByte: time.Second / (10 << 20), Jitter: time.Millisecond,
					WireDelay: tt.wire,
				})
				client := cluster.client(t)

				lat := &latencies{}
				bi, err := NewBulkIndexer(BulkIndexerConfig{
					Client:        client,
					NumWorkers:    tt.numWorkers,
					FlushBytes:    256 << 10,
					FlushInterval: time.Second,
					RetryPolicy: RetryPolicyFunc(func(attempt int, e *BulkError) (time.Duration, bool) {
						return 5 * time.Millisecond, e.Kind == KindRejected && attempt < 100
					}),
				})
				require.NoError(t, err)

				added := steadyLoad(t, bi, lat, docBytes)

				time.Sleep(warmup)
				for i := range intervals {
					cluster.reset()
					lat.reset()
					start := time.Now()
					time.Sleep(interval)
					elapsed := time.Since(start)

					var indexed, rejects, wait, completed, busy int64
					var peakQueue, peakOut int64
					for _, n := range cluster.truth() {
						indexed += n.IndexedBytes
						rejects += n.PoolRejects + n.BreakerRejects + n.ItemRejects
						wait += int64(n.Wait)
						completed += n.Completed
						busy += int64(n.Busy)
						peakQueue = max(peakQueue, n.PeakQueue)
						peakOut = max(peakOut, n.PeakOutstanding)
					}
					waitPerReq := time.Duration(0)
					if completed > 0 {
						waitPerReq = time.Duration(wait / completed)
					}
					p50, p99, acked := lat.percentiles()
					t.Logf("%q interval %d: %.1f MiB/s, threads busy %.0f%%, 429s %d, queue peak %d, "+
						"outstanding peak %d, queue wait %s/req, Add to OnSuccess p50 %s p99 %s (%d docs)",
						name, i+1, float64(indexed)/elapsed.Seconds()/(1<<20),
						100*float64(busy)/float64(elapsed)/float64(nodes*threads),
						rejects, peakQueue, peakOut, waitPerReq.Round(time.Microsecond),
						p50.Round(time.Millisecond), p99.Round(time.Millisecond), acked)

					require.Zero(t, rejects, "a settled client is refused nothing")
					// A client that held all of MaxMemoryBytes would take, for every document,
					// as long as that memory takes to drain at the rate measured. Each node's
					// hold window keeps what is queued in the client near what its requests out
					// need, a small fraction of that, however fast the machine runs.
					mibps := float64(indexed) / elapsed.Seconds() / (1 << 20)
					drain := time.Duration(float64(bi.(*bulkClient).config.MaxMemoryBytes) / (1 << 20) / mibps * float64(time.Second))
					require.Less(t, p99, drain/4,
						"a document waits for its node's queue, not for MaxMemoryBytes to drain (%s at %.1f MiB/s)", drain, mibps)
				}

				n := added()
				require.NoError(t, bi.Close(t.Context()))
				stats := bi.Stats()
				require.EqualValues(t, n, stats.NumIndexed, "every document is indexed, 429s and all")
				require.Zero(t, stats.NumFailed)
				require.Empty(t, cluster.unknownRequests(), "the transport asked for nothing the fake does not serve")
			})
		})
	}
}

// steadyLoad starts producers that add documents of docBytes each to bi until the
// test ends or the returned function is called, which stops them and returns how
// many were added. Each document's OnSuccess records in lat how long it took from
// Add.
func steadyLoad(t *testing.T, bi BulkIndexer, lat *latencies, docBytes int) func() int64 {
	t.Helper()

	body := `{"f":"` + strings.Repeat("x", docBytes) + `"}`
	onSuccess := func(_ context.Context, item BulkIndexerItem, _ opensearchapi.BulkRespItem) {
		lat.record(item.Metadata.(time.Time))
	}

	ctx, cancel := context.WithCancel(t.Context())
	var seq atomic.Int64
	var wg sync.WaitGroup
	const producers = 64
	for range producers {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := seq.Add(1)
				err := bi.Add(ctx, BulkIndexerItem{
					Index: "idx", Action: actionIndex, DocumentID: fmt.Sprint("d", i),
					Body: strings.NewReader(body), Metadata: time.Now(), OnSuccess: onSuccess,
				})
				if err != nil {
					seq.Add(-1)
					if ctx.Err() == nil {
						t.Errorf("Add %d: %v", i, err)
					}

					return
				}
			}
		})
	}

	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			wg.Wait()
		})
	}
	t.Cleanup(stop)

	return func() int64 {
		stop()

		return seq.Load()
	}
}

// latencies collects how long documents took from Add to OnSuccess, for those
// acknowledged since the last reset.
type latencies struct {
	mu    sync.Mutex
	since time.Time
	d     []time.Duration
}

func (l *latencies) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.since, l.d = time.Now(), l.d[:0]
}

func (l *latencies) record(added time.Time) {
	d := time.Since(added)
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.since.IsZero() {
		l.d = append(l.d, d)
	}
}

// percentiles returns the median and 99th percentile of what was recorded, and how
// many were.
func (l *latencies) percentiles() (time.Duration, time.Duration, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.d) == 0 {
		return 0, 0, 0
	}
	s := slices.Clone(l.d)
	slices.Sort(s)

	return s[len(s)/2], s[len(s)*99/100], len(s)
}

// TestBulkIndexerReportsItsQueuesAndWindows: what the bulk client's controllers do
// is visible from outside it. Against a fakeOpenSearch whose nodes drain slower
// than the producers add, in a synctest bubble so that the client always outpaces
// the fake, each node reports a hold window below MaxMemoryBytes, Add waits for
// the nodes, buffers report the time they queued, each request event carries its
// share of that time, and each node reports its write threads, the share of a
// request's time spent at it, and the request limit both give.
func TestBulkIndexerReportsItsQueuesAndWindows(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const nodes, threads = 3, 2
		cluster := newFakeOpenSearch(fakeOSConfig{
			Nodes:      nodes,
			Processors: threads,
			Pools:      map[string]fakePoolConfig{poolNameWrite: {Type: fakePoolFixed, Size: threads, Queue: 50}},
			Indices:    map[string]int{"idx": 48},
			Fixed:      time.Millisecond, PerByte: time.Second / (2 << 20), Jitter: time.Millisecond,
		})
		client := cluster.client(t)

		events := &eventLog{}
		bi, err := NewBulkIndexer(BulkIndexerConfig{
			Client: client, FlushBytes: 256 << 10, FlushInterval: time.Second, Observer: events,
		})
		require.NoError(t, err)
		added := steadyLoad(t, bi, &latencies{}, 1024)
		time.Sleep(5 * time.Second)

		stats := bi.Stats()
		targets := bi.GetTargetStats(nil)
		n := added()
		// A bubble ends only when every goroutine in it has, so the bulk client is
		// closed here and not left to a cleanup.
		require.NoError(t, bi.Close(t.Context()))
		final := bi.Stats()
		finalTargets := bi.GetTargetStats(nil)
		require.EqualValues(t, n, final.NumIndexed)

		require.NotZero(t, stats.SojournDuration, "buffers report the time they queued")
		var queued time.Duration
		events.mu.Lock()
		for _, e := range events.requests {
			if e.Attempt > 1 {
				require.Zero(t, e.Queued, "a retry does not count its buffer's wait again")
			}
			queued += e.Queued
		}
		events.mu.Unlock()
		require.Equal(t, final.SojournDuration, queued, "each request event carries its buffer's share of SojournDuration")
		require.NotZero(t, stats.NumNodeBlockedAdds, "Add waited for a node, not only for MaxMemoryBytes")
		// GetStats loads each counter on its own, so the part and the whole are
		// compared once nothing moves them.
		require.LessOrEqual(t, final.NumNodeBlockedAdds, final.NumBlockedAdds)
		require.LessOrEqual(t, final.NodeBlockedAddDuration, final.BlockedAddDuration)

		require.Len(t, targets, nodes)
		var reductions uint64
		for _, ts := range targets {
			require.NotEmpty(t, ts.Name)
			require.Less(t, ts.HoldWindow, stats.MaxMemoryBytes, "%q: the hold window is below MaxMemoryBytes", ts.Name)
			require.EqualValues(t, threads, ts.WriteThreads, ts.Name)
			require.InDelta(t, 1, ts.ServerShare, 0.5, "%q: no time on the wire", ts.Name)
			require.GreaterOrEqual(t, ts.RequestLimit, uint64(nodeReqsPerWriteThread*threads), ts.Name)
			require.NotZero(t, ts.WindowBytes, ts.Name)
			require.NotZero(t, ts.SojournDuration, ts.Name)
			require.NotZero(t, ts.NumRequests, ts.Name)
			reductions += ts.HoldReductions[HoldReductionSojourn]
			t.Logf("%q: held %d KiB of %d KiB, reductions %v, request limit %d (threads %d, share %.2f), window %d KiB, "+
				"blocked adds %d for %s, sojourn mean %s",
				ts.Name, ts.HeldBytes>>10, ts.HoldWindow>>10, ts.HoldReductions, ts.RequestLimit, ts.WriteThreads,
				ts.ServerShare, ts.WindowBytes>>10, ts.NumBlockedAdds, ts.BlockedAddDuration.Round(time.Millisecond),
				(ts.SojournDuration / time.Duration(max(ts.NumRequests, 1))).Round(time.Microsecond)) //nolint:gosec // a request count fits int64
		}
		require.NotZero(t, reductions, "buffers that queued longer than a request takes are counted by cause")

		var nodeBlocked uint64
		for _, ts := range finalTargets {
			nodeBlocked += ts.NumBlockedAdds
		}
		require.Equal(t, final.NumNodeBlockedAdds, nodeBlocked, "the nodes' waits add up to the job's")
	})
}
