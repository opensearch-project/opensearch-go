// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"fmt"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// TestBulkIndexerKeepsOrderOfDocumentsWithoutAShard: documents of one order key
// are written in the order they were added whether or not the bulk client can
// place them in a shard. With no shard router and the server holding every
// request, a write waits for an earlier one of the same key, where a write of
// another key goes out with it. The key is the index with the document id, else
// the routing value.
func TestBulkIndexerKeepsOrderOfDocumentsWithoutAShard(t *testing.T) {
	t.Parallel()

	type doc struct {
		index, id, routing string
	}

	tests := []struct {
		name        string
		configIndex string
		docs        []doc
		// wantOut is how many requests are out together while the server holds them.
		wantOut int
		// inOrder is whether every document must reach the server in the order added.
		inOrder bool
	}{
		{
			name:    "one id written five times",
			docs:    []doc{{"idx", "a", ""}, {"idx", "a", ""}, {"idx", "a", ""}, {"idx", "a", ""}, {"idx", "a", ""}},
			wantOut: 1,
			inOrder: true,
		},
		{
			name:    "one routing value written twice",
			docs:    []doc{{"idx", "", "r"}, {"idx", "", "r"}},
			wantOut: 1,
			inOrder: true,
		},
		{
			name:        "one id, once with the item's index and once with the indexer's",
			configIndex: "idx",
			docs:        []doc{{"idx", "a", ""}, {"", "a", ""}},
			wantOut:     1,
			inOrder:     true,
		},
		{
			name:    "different ids",
			docs:    []doc{{"idx", "a", ""}, {"idx", "b", ""}},
			wantOut: 2,
		},
		{
			name:    "one id in two indexes",
			docs:    []doc{{"idx-a", "a", ""}, {"idx-b", "a", ""}},
			wantOut: 2,
		},
		{
			name:    "an id and a routing value that are the same string",
			docs:    []doc{{"idx", "a", ""}, {"idx", "", "a"}},
			wantOut: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := newFakeServer(newFakeCluster(nil, "n0"))
			server.gate = make(chan struct{})
			server.entered = make(chan string, len(tt.docs))

			// One byte sends every document as a request of its own.
			bi := newBulkClient(t, server, BulkIndexerConfig{
				ShardRouter: NoShardRouter, FlushBytes: 1, FlushInterval: time.Hour, Index: tt.configIndex,
			})

			added := make([]int, 0, len(tt.docs))
			for i, d := range tt.docs {
				seq := i + 1
				item := BulkIndexerItem{Index: d.index, Action: actionIndex, DocumentID: d.id, Body: seqBody(seq)}
				if d.routing != "" {
					item.Routing = &d.routing
				}
				require.NoError(t, bi.Add(t.Context(), item))
				added = append(added, seq)
			}

			for i := range tt.wantOut {
				select {
				case <-server.entered:
				case <-time.After(10 * time.Second):
					require.FailNow(t, "requests must be out together", "only %d of %d", i, tt.wantOut)
				}
			}
			require.Eventually(t, func() bool { return sealedWaiting(bi) == len(tt.docs)-tt.wantOut },
				10*time.Second, 10*time.Millisecond, "the rest wait for the earlier writes of their key")

			close(server.gate)
			require.NoError(t, bi.Close(t.Context()))

			var seqs []int
			for _, req := range server.requests() {
				for _, a := range req.actions {
					seqs = append(seqs, a.seq)
				}
			}
			if tt.inOrder {
				require.Equal(t, added, seqs, "in the order added, none lost")
			} else {
				require.ElementsMatch(t, added, seqs, "none lost")
			}
			require.Equal(t, tt.wantOut, server.maxInflight())

			sched := bi.(*bulkClient).sched
			sched.Lock()
			defer sched.Unlock()
			require.Empty(t, sched.lastByID, "nothing is remembered once the buffers have finished")
		})
	}
}

// sealedWaiting is how many sealed buffers the bulk client holds back from sending.
func sealedWaiting(bi BulkIndexer) int {
	sched := bi.(*bulkClient).sched
	sched.Lock()
	defer sched.Unlock()

	return len(sched.sealed)
}

// TestBulkIndexerWithoutAShardMapIsNotHeldToTheCPUs: with no shard map the bulk
// client has one node standing for the cluster, and the transport reports no window
// for it. Nothing caps the requests to it by count, and least of all the local CPUs:
// a request out waits on the network and the cluster, not on a CPU here. Every
// sealed buffer goes out at once, more than GOMAXPROCS of them, and only
// MaxMemoryBytes, the byte window and NumWorkers, when set, hold them back.
func TestBulkIndexerWithoutAShardMapIsNotHeldToTheCPUs(t *testing.T) {
	t.Parallel()

	want := 2*runtime.GOMAXPROCS(0) + 4

	server := newFakeServer(newFakeCluster(nil, "n0"))
	server.gate = make(chan struct{})
	server.entered = make(chan string, want)

	// One byte sends every document as a request of its own.
	bi := newBulkClient(t, server, BulkIndexerConfig{
		ShardRouter: NoShardRouter, FlushBytes: 1, FlushInterval: time.Hour,
	})

	for i := range want {
		addDoc(t, bi, "idx", fmt.Sprint("d", i), i)
	}
	for i := range want {
		select {
		case <-server.entered:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "requests must be out together", "only %d of %d", i, want)
		}
	}
	require.Zero(t, sealedWaiting(bi), "none waits")

	close(server.gate)
	require.NoError(t, bi.Close(t.Context()))
	require.Equal(t, want, server.maxInflight())
}

// TestBulkIndexerRepeatedIDWaitsAlone: a document that belongs to no shard and
// repeats the id of one still out waits for that request on its own. The other
// documents it was added among do not wait with it, so a stream with a few
// repeated ids keeps as many requests out as one without. Once the earlier request
// is answered the held document joins the buffer being filled, and goes out in a
// full request rather than one of its own.
func TestBulkIndexerRepeatedIDWaitsAlone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const perBatch = 4

		// Each batch of the stream starts with the last id of the batch before it.
		stream := []string{
			"d-0", "d-1", "d-2", "d-3",
			"d-3", "e-1", "e-2", "e-3",
			"e-3", "f-1", "f-2", "f-3",
			"f-3", "g-1", "g-2", "g-3",
		}

		server := stalledServer()
		cfg := fixedBatches(docBytes("idx", "d-0", 100), perBatch)
		cfg.ShardRouter = NoShardRouter
		cfg.NumWorkers = 8
		bi := newBulkClient(t, server, cfg)

		for i, id := range stream {
			addDoc(t, bi, "idx", id, 100+i)
		}

		// The first three batches go out together: a repeat of an id in the same
		// batch joins it, and only the repeat of an id in an earlier batch waits.
		for range 3 {
			receive(t, server.entered)
		}
		requireNothingOn(t, server.entered, "the last batch is not full and must stay open")
		require.Zero(t, sealedWaiting(bi), "no buffer waits behind an earlier request")

		// Once the first batch is answered the repeat of its last id joins the open
		// buffer, which that makes full.
		close(server.gate)
		receive(t, server.entered)
		require.NoError(t, bi.Close(t.Context()))

		reqs := server.requests()
		require.Len(t, reqs, 4)
		for _, r := range reqs {
			require.Len(t, r.actions, perBatch, "every request is full")
		}

		ids := func(r sentRequest) []string {
			out := make([]string, 0, len(r.actions))
			for _, a := range r.actions {
				out = append(out, a.meta.DocumentID)
			}

			return out
		}
		require.ElementsMatch(t, []string{"d-3", "g-1", "g-2", "g-3"}, ids(reqs[3]),
			"the held repeat goes out with the documents added after it")

		bySeq := map[string][]int{}
		for _, r := range reqs {
			for _, a := range r.actions {
				bySeq[a.meta.DocumentID] = append(bySeq[a.meta.DocumentID], a.seq)
			}
		}
		for i, id := range stream {
			require.Contains(t, bySeq[id], 100+i, "none lost")
		}
		for id, seqs := range bySeq {
			require.IsIncreasing(t, seqs, "the documents of %q reach the server in the order added", id)
		}
	})
}

// TestBulkIndexerFlushSendsAHeldIDAfterItsEarlierWrite: a Flush while a document
// waits for an earlier request with its id seals the held document too, and waits
// for it. It is sent once the earlier request is answered, after it.
func TestBulkIndexerFlushSendsAHeldIDAfterItsEarlierWrite(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		server := stalledServer()
		cfg := fixedBatches(docBytes("idx", "a", 1), 4)
		cfg.ShardRouter = NoShardRouter
		cfg.NumWorkers = 4
		bi := newBulkClient(t, server, cfg)
		indexer := bi.(*bulkClient)

		addDoc(t, bi, "idx", "a", 1)
		indexer.sched.Lock()
		first := indexer.sched.sink.sink.open
		indexer.sched.seal(first, flushRequested, t.Context())
		indexer.sched.Unlock()
		receive(t, server.entered)

		addDoc(t, bi, "idx", "a", 2) // Waits for the first request.
		addDoc(t, bi, "idx", "b", 3) // Does not.

		flushed := make(chan error, 1)
		go func() { flushed <- bi.Flush(t.Context()) }()
		receive(t, server.entered) // "b", sent by the flush beside the first request.

		requireNothingOn(t, flushed, "Flush must wait for the held document")

		close(server.gate)
		require.NoError(t, <-flushed)
		require.NoError(t, bi.Close(t.Context()))

		var seqs []int
		for _, r := range server.requests() {
			for _, a := range r.actions {
				if a.meta.DocumentID == "a" {
					seqs = append(seqs, a.seq)
				}
			}
		}
		require.Equal(t, []int{1, 2}, seqs, "the writes of one id reach the server in the order added")
		require.Len(t, server.requests(), 3)
	})
}

// TestBulkIndexerRepeatedIDsShareOneHeldBuffer: the documents that wait for a
// request still out gather in one buffer that follows it, however many times an id
// repeats, and not in a new buffer for each repeat. Once the request is answered
// the writes of each id reach the server in the order added, and none is lost.
func TestBulkIndexerRepeatedIDsShareOneHeldBuffer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		server := stalledServer()
		cfg := fixedBatches(docBytes("idx", "a", 1), 8)
		cfg.ShardRouter = NoShardRouter
		cfg.NumWorkers = 4
		bi := newBulkClient(t, server, cfg)
		indexer := bi.(*bulkClient)

		addDoc(t, bi, "idx", "a", 1)
		addDoc(t, bi, "idx", "b", 2)
		indexer.sched.Lock()
		indexer.sched.seal(indexer.sched.sink.sink.open, flushRequested, t.Context())
		indexer.sched.Unlock()
		receive(t, server.entered)

		// The first repeat of "a" opens the held buffer. A repeat of "b" finds it
		// through the buffer still out, which "b" was last added to; a second repeat
		// of "a" finds it as the buffer "a" was last added to.
		addDoc(t, bi, "idx", "a", 3)
		addDoc(t, bi, "idx", "b", 4)
		addDoc(t, bi, "idx", "a", 5)

		indexer.sched.Lock()
		live := len(indexer.sched.live)
		held := indexer.sched.lastByID[indexer.orderKeyFor(BulkIndexerItem{Index: "idx", DocumentID: "a"})]
		indexer.sched.Unlock()
		require.Equal(t, 2, live, "the request out and one buffer that follows it")
		require.NotNil(t, held)
		require.Len(t, held.items, 3, "all three repeats wait in the same buffer")

		close(server.gate)
		require.NoError(t, bi.Close(t.Context()))

		bySeq := map[string][]int{}
		for _, r := range server.requests() {
			for _, a := range r.actions {
				bySeq[a.meta.DocumentID] = append(bySeq[a.meta.DocumentID], a.seq)
			}
		}
		require.Equal(t, map[string][]int{"a": {1, 3, 5}, "b": {2, 4}}, bySeq, "in the order added, none lost")
	})
}
