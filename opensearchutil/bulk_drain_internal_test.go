// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestBulkIndexerFlushThatEndedStillLetsBufferReportItsError: a Flush whose
// context ends returns the context's error, so the failure of the buffer it was
// waiting for must reach OnUnhandledError, since nobody else is waiting for it.
func TestBulkIndexerFlushThatEndedStillLetsBufferReportItsError(t *testing.T) {
	t.Parallel()

	var (
		held    = make(chan struct{}, 1)
		release = make(chan struct{})
	)
	client := newBulkTestClient(t, withInfo(func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/_bulk") {
			return defaultRoundTripFunc(req)
		}
		held <- struct{}{}
		<-release

		return jsonResponse(http.StatusInternalServerError, `{"error":"boom"}`), nil
	}), withoutTransportRetry)

	onErrors := make(chan error, 4)
	var reported atomic.Int64
	bi := newBulkIndexer(t, BulkIndexerConfig{
		NumWorkers: 1,
		Client:     client,
		// One byte sends the buffer on size, with no Flush involved.
		FlushBytes: 1,
		OnUnhandledError: func(_ context.Context, err error) {
			reported.Add(1)
			onErrors <- err
		},
	})

	require.NoError(t, bi.Add(t.Context(), BulkIndexerItem{
		Action: "index", DocumentID: "a", Body: strings.NewReader(`{"a":1}`),
	}))
	<-held

	flushCtx, cancel := context.WithCancel(t.Context())
	flushed := make(chan error, 1)
	go func() { flushed <- bi.Flush(flushCtx) }()

	// Flush has joined the buffer once the cancel can end it; the request is held,
	// so the buffer is still in flight.
	require.Eventually(t, func() bool {
		s := bi.(*bulkClient).sched
		s.Lock()
		defer s.Unlock()
		for b := range s.live {
			if b.waiters > 0 {
				return true
			}
		}

		return false
	}, 10*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-flushed, context.Canceled)

	close(release)
	require.NoError(t, bi.Close(t.Context()))

	require.Equal(t, int64(1), reported.Load(), "the failure reaches OnUnhandledError once, as it would without the Flush")
	require.ErrorContains(t, <-onErrors, "boom")
}

// TestBulkIndexerAddRacingCloseIsSentOrRefused: an Add that runs while Close is
// draining either has its document sent, or returns ErrBulkClientClosed. It is never
// failed as canceled, since nobody canceled the bulk client.
func TestBulkIndexerAddRacingCloseIsSentOrRefused(t *testing.T) {
	t.Parallel()

	for range 50 {
		server := newFakeServer(newFakeCluster(nil, "n0"))
		var canceled atomic.Int64
		bi := newBulkClient(t, server, BulkIndexerConfig{
			ShardRouter: NoShardRouter, FlushInterval: time.Hour,
		})

		const adders = 8
		var wg sync.WaitGroup
		start := make(chan struct{})
		var refused, added atomic.Int64
		for a := range adders {
			wg.Go(func() {
				<-start
				for i := 0; ; i++ {
					err := bi.Add(t.Context(), BulkIndexerItem{
						Index: "idx", Action: actionIndex, DocumentID: fmt.Sprintf("d-%d-%d", a, i), Body: seqBody(i),
						OnError: func(_ context.Context, _ BulkIndexerItem, err *BulkError) {
							if errors.Is(err, ErrBulkClientCanceled) {
								canceled.Add(1)
							}
						},
					})
					if errors.Is(err, ErrBulkClientClosed) {
						refused.Add(1)

						return
					}
					added.Add(1)
				}
			})
		}
		close(start)
		// Close once the adders have added some documents, so that Adds run on both
		// sides of it.
		for added.Load() < adders {
			runtime.Gosched()
		}
		require.NoError(t, bi.Close(t.Context()))
		wg.Wait()

		require.Zero(t, canceled.Load(), "an Add that races Close is not failed as canceled")
		require.EqualValues(t, adders, refused.Load())
	}
}
