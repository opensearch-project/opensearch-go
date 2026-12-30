// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// orderTrackingServer holds bulk requests that carry a filler document until hold
// closes, and records how many concurrent requests carry document D of index idx
// and the order D's sequences were applied in.
type orderTrackingServer struct {
	hold chan struct{}
	mu   sync.Mutex
	inD  int
	maxD int
	seqD []int
	reqs int
}

func (s *orderTrackingServer) roundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(req.URL.Path, "/_bulk") {
		return defaultRoundTripFunc(req)
	}
	raw, _ := io.ReadAll(req.Body)
	actions := parseRecordedActions(string(raw))
	var filler bool
	var dSeqs []int
	for _, a := range actions {
		if a.meta.DocumentID == "filler" {
			filler = true
		}
		if a.meta.Index == "idx" && a.meta.DocumentID == "D" {
			dSeqs = append(dSeqs, a.seq)
		}
	}
	s.mu.Lock()
	s.reqs++
	s.mu.Unlock()
	if filler {
		<-s.hold
	}
	if len(dSeqs) > 0 {
		s.mu.Lock()
		s.inD++
		s.maxD = max(s.maxD, s.inD)
		s.mu.Unlock()
		// Let a concurrent request for D overtake this one, as the network may.
		if dSeqs[0] == 1 {
			time.Sleep(100 * time.Millisecond)
		}
		s.mu.Lock()
		s.inD--
		s.seqD = append(s.seqD, dSeqs...)
		s.mu.Unlock()
	}

	return bulkOKResponse(len(actions)), nil
}

// TestBulkIndexerUnplacedItemQueuedAfterFirstPlacementDuringMemoryWait: an item
// place left unplaced because the router did not know its index waits for memory.
// Meanwhile another Add sees the index become known and runs firstPlacement,
// whose drain cannot include the waiting item. After memory is available the item
// must be placed on a shard, and a later write of the same document must not
// overtake it.
func TestBulkIndexerUnplacedItemQueuedAfterFirstPlacementDuringMemoryWait(t *testing.T) {
	t.Parallel()

	cluster := newFakeCluster(map[string]ShardMap{"idx": DefaultShardMap(2)}, "n0")
	cluster.setUnknown("idx", true)
	srv := &orderTrackingServer{hold: make(chan struct{})}
	client := newBulkTestClient(t, srv.roundTrip)
	bi, err := NewBulkIndexer(BulkIndexerConfig{
		Client: client, ShardRouter: cluster,
		MaxMemoryBytes: 1000, FlushBytes: 1 << 20, FlushInterval: time.Hour,
	})
	require.NoError(t, err)
	b := bi.(*bulkClient)

	require.NoError(t, bi.Add(t.Context(), BulkIndexerItem{
		Index: "other", Action: actionIndex, DocumentID: "filler",
		Body: strings.NewReader(`{"x":"` + strings.Repeat("x", 550) + `"}`),
	}))
	flushDone := make(chan error, 1)
	go func() { flushDone <- bi.Flush(context.Background()) }()
	require.Eventually(t, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.reqs == 1
	}, 5*time.Second, time.Millisecond)

	g2 := make(chan error, 1)
	go func() {
		g2 <- bi.Add(context.Background(), BulkIndexerItem{
			Index: "idx", Action: actionIndex, DocumentID: "D", Body: seqBody(1),
		})
	}()
	require.Eventually(t, func() bool { return b.budget.waiting() == 1 },
		5*time.Second, time.Millisecond)

	cluster.setUnknown("idx", false)
	g1 := make(chan error, 1)
	go func() {
		g1 <- bi.Add(context.Background(), BulkIndexerItem{
			Index: "idx", Action: actionIndex, DocumentID: "E", Body: seqBody(1),
		})
	}()
	require.Eventually(t, func() bool {
		if b.placement.TryLock() {
			b.placement.Unlock()
			return false
		}
		return true
	}, 5*time.Second, time.Millisecond, "G1 holds the placement lock in firstPlacement")

	close(srv.hold)
	require.NoError(t, <-g2)
	require.NoError(t, <-g1)
	require.NoError(t, <-flushDone)

	require.NoError(t, bi.Add(context.Background(), BulkIndexerItem{
		Index: "idx", Action: actionIndex, DocumentID: "D", Body: seqBody(2),
	}))
	require.NoError(t, bi.Flush(context.Background()))
	require.NoError(t, bi.Close(context.Background()))

	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Equal(t, 1, srv.maxD, "two requests for one document were in flight together")
	require.Equal(t, []int{1, 2}, srv.seqD, "writes of one document must reach the server in the order added")
}
