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
// starts at maxCwnd and admits anything there, until it is started at its initial
// window, from which it doubles each round trip until a reduction. A buffer whose sojourn in the bulk
// client was longer than srtt, or a 429, halves it to what is held, and never below
// two mss. As NewReno does, it is not reduced again until the node has accepted
// what was out to it at the reduction, and in congestion avoidance it grows by mss for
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
		require.False(t, w.ack(mss, rtt, rtt/2, holdLoad{held: 5_000, flight: 5_000}))
		require.Equal(t, maxCwnd, w.cwnd)
	})

	t.Run("a sojourn over srtt halves it to what is held", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.ack(mss, rtt, 0, holdLoad{held: 0, flight: 0})
		require.True(t, w.ack(mss, rtt, 2*rtt, holdLoad{held: 5_000, flight: 5_000}))
		require.Equal(t, int64(2_500), w.cwnd)
		require.False(t, w.admits(2_450, 100))
		require.True(t, w.admits(2_400, 100))
	})

	t.Run("not reduced again until what was out is accepted", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		require.True(t, w.rejected(holdLoad{held: 5_000, flight: 1_000}))
		require.False(t, w.rejected(holdLoad{held: 3_000, flight: 1_000}), "the requests out at the reduction were sent before it")
		w.ack(1_000, rtt, 0, holdLoad{held: 3_000, flight: 1_000})
		require.True(t, w.rejected(holdLoad{held: 3_000, flight: 1_000}), "a 429 to a request sent after it is a new one")
	})

	t.Run("a queue behind the requests out does not hold off the next reduction", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.ack(mss, rtt, 0, holdLoad{held: 0, flight: 0})
		require.True(t, w.ack(mss, rtt, 2*rtt, holdLoad{held: 8_000, flight: 400}))
		require.Equal(t, int64(4_000), w.cwnd)
		for range 3 {
			require.False(t, w.ack(mss, rtt, 2*rtt, holdLoad{held: 7_000, flight: 400}), "within a round trip of the reduction")
		}
		require.True(t, w.ack(mss, rtt, 2*rtt, holdLoad{held: 6_000, flight: 400}), "a round trip after it, though 8000 bytes were held")
		require.Equal(t, int64(2_000), w.cwnd)
	})

	t.Run("never below two mss", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		require.True(t, w.rejected(holdLoad{held: 100, flight: 100}))
		require.Equal(t, 2*mss, w.cwnd)
	})

	t.Run("start sets the initial window once", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.start(0)
		require.Equal(t, maxCwnd, w.cwnd, "a node with no request limit stays wide open")
		w.start(1_000)
		require.Equal(t, int64(1_000), w.cwnd)
		w.start(3_000)
		require.Equal(t, int64(1_000), w.cwnd, "the window starts once")
	})

	t.Run("start keeps a reduction", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.rejected(holdLoad{held: 800, flight: 800})
		w.start(1_000)
		require.Equal(t, int64(400), w.cwnd)
	})

	t.Run("start is no less than minCwnd", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.start(1)
		require.Equal(t, 2*mss, w.cwnd)
	})

	t.Run("slow start doubles in a round trip until reduced", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.start(1_000)
		for acked := int64(0); acked < 1_000; acked += mss {
			w.ack(mss, rtt, 0, holdLoad{held: 1_000, flight: 1_000})
		}
		require.Equal(t, int64(2_000), w.cwnd, "a window's worth accepted doubles it")
		require.True(t, w.ack(mss, rtt, 2*rtt, holdLoad{held: 2_000, flight: 1_000}))
		require.Equal(t, int64(1_000), w.cwnd)
		require.Equal(t, int64(1_000), w.ssthresh, "the reduction ends slow start")
		w.ack(mss, rtt, 0, holdLoad{held: 1_000, flight: 1_000})
		require.Equal(t, int64(1_000), w.cwnd, "past ssthresh, growth is by mss a window")
	})

	t.Run("slow start stops at maxCwnd", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.start(maxCwnd - mss)
		w.ack(10*mss, rtt, 0, holdLoad{held: 0, flight: 0})
		require.Equal(t, maxCwnd, w.cwnd)
	})

	t.Run("grows by mss for each cwnd accepted", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(mss, maxCwnd)
		w.rejected(holdLoad{held: 2_000, flight: 2_000})
		before := w.cwnd
		for acked := int64(0); acked < before; acked += mss {
			w.ack(mss, rtt, 0, holdLoad{held: before, flight: before})
		}
		require.Equal(t, before+mss, w.cwnd)
	})

	t.Run("fixed never changes", func(t *testing.T) {
		t.Parallel()

		w := newHoldWindow(maxCwnd, maxCwnd)
		require.False(t, w.rejected(holdLoad{held: 5_000, flight: 5_000}))
		require.False(t, w.ack(mss, rtt, 10*rtt, holdLoad{held: 5_000, flight: 5_000}))
		require.Equal(t, maxCwnd, w.cwnd)
	})
}
