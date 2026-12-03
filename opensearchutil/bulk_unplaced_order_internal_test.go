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

// TestBulkIndexerWithoutAShardMapKeepsOneRequestPerCPUOut: with no shard map the
// bulk client has one node standing for the cluster, and the transport reports no window
// for it. When NumWorkers is not set the node's request window is GOMAXPROCS, the CPUs
// the program may use, which follows a container's CPU limit, and that window
// is then the only cap on requests out, so a cluster of any size is not held to what
// one or two requests carry. (With NumWorkers set, the window and the global cap are
// the same number and cannot be told apart.)
func TestBulkIndexerWithoutAShardMapKeepsOneRequestPerCPUOut(t *testing.T) {
	t.Parallel()

	want := runtime.GOMAXPROCS(0)

	server := newFakeServer(newFakeCluster(nil, "n0"))
	server.gate = make(chan struct{})
	server.entered = make(chan string, want+8)

	// One byte sends every document as a request of its own.
	bi := newBulkClient(t, server, BulkIndexerConfig{
		ShardRouter: NoShardRouter, FlushBytes: 1, FlushInterval: time.Hour,
	})

	const extra = 4
	for i := range want + extra {
		addDoc(t, bi, "idx", fmt.Sprint("d", i), i)
	}
	for i := range want {
		select {
		case <-server.entered:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "requests must be out together", "only %d of %d", i, want)
		}
	}
	require.Eventually(t, func() bool { return sealedWaiting(bi) == extra },
		10*time.Second, 10*time.Millisecond, "the rest wait for the window")

	close(server.gate)
	require.NoError(t, bi.Close(t.Context()))
	require.Equal(t, want, server.maxInflight())
}
