// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestHoldWindow: a node's hold window is a congestion window in TCP's terms. It
// starts at maxCwnd and admits anything there. A buffer whose sojourn in the bulk
// client was longer than srtt, or a 429, halves it to what is held, and never below
// two mss. As NewReno does, it is not reduced again until the node has accepted
// what was held at the reduction, and in congestion avoidance it grows by mss for
// each cwnd of bytes accepted.
func TestHoldWindow(t *testing.T) {
	t.Parallel()

	const (
		mss     = int64(100)
		maxCwnd = int64(10_000)
		rtt     = 10 * time.Millisecond
	)

	t.Run("at maxCwnd it admits anything", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		require.True(t, w.admits(2*maxCwnd, maxCwnd))
	})

	t.Run("a sojourn under srtt leaves it alone", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		require.False(t, w.ack(mss, rtt, rtt/2, 5_000))
		require.Equal(t, maxCwnd, w.cwnd)
	})

	t.Run("a sojourn over srtt halves it to what is held", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.ack(mss, rtt, 0, 0)
		require.True(t, w.ack(mss, rtt, 2*rtt, 5_000))
		require.Equal(t, int64(2_500), w.cwnd)
		require.False(t, w.admits(2_450, 100))
		require.True(t, w.admits(2_400, 100))
	})

	t.Run("not reduced again until what was held is accepted", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		require.True(t, w.rejected(5_000))
		require.False(t, w.rejected(3_000), "the buffers held at the reduction are answered by it")
		for range 5 {
			w.ack(1_000, rtt, 0, 3_000)
		}
		require.True(t, w.rejected(3_000), "a queue the node has worked through is a new one")
	})

	t.Run("never below two mss", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		require.True(t, w.rejected(100))
		require.Equal(t, 2*mss, w.cwnd)
	})

	t.Run("grows by mss for each cwnd accepted", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.rejected(2_000)
		before := w.cwnd
		for acked := int64(0); acked < before; acked += mss {
			w.ack(mss, rtt, 0, before)
		}
		require.Equal(t, before+mss, w.cwnd)
	})

	t.Run("fixed never changes", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(maxCwnd, maxCwnd)
		require.False(t, w.rejected(5_000))
		require.False(t, w.ack(mss, rtt, 10*rtt, 5_000))
		require.Equal(t, maxCwnd, w.cwnd)
	})
}
