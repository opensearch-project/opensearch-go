// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchutil

import "time"

// holdWindow is a congestion window, in bytes, on what the bulk client holds for one
// node: its open buffers, the sealed buffers waiting to be sent, and the requests
// out to it. Add waits on it for a document bound for the node, so the documents the
// bulk client takes for a node follow how fast the node drains them, and
// MaxMemoryBytes is left as the ceiling of what every node holds together, for the
// process's sake.
//
// Bytes held past what is out to the node and what its shards are filling only
// queue in the bulk client, adding to every document's time from Add to its
// callback and nothing to throughput: the bufferbloat of a network whose buffers
// are larger than its bandwidth-delay product. The window keeps that queue short in
// TCP's terms (RFC 5681), with two congestion signals:
//
//   - a 429 from the node, the analog of a lost segment: the node itself is full;
//   - a sealed buffer whose sojourn in the bulk client, from sealing to sending, was
//     longer than srtt, the smoothed time a request to the node takes: the queue
//     here has grown past what keeps the requests out busy, as CoDel reads a
//     packet's sojourn time. Only time spent queued is read, not the request's own
//     latency, so a node that is slow, or far away, keeps its window.
//
// The window starts at maxCwnd, MaxMemoryBytes, where it holds back nothing that
// MaxMemoryBytes would not, until the node reports its write pool. It then starts
// over at an initial window, two full buffers for each request the node may have
// out: about what is out to the node and filling behind it once its write threads
// are busy, from Little's law. From there it is in slow start (RFC 5681): cwnd
// grows by every byte the node accepts, about doubling each round trip, until a
// signal reduces it, so a node that drains faster than the initial window allows
// reaches its operating point in a few round trips, and one slower holds little
// before the first reduction. Either signal sets cwnd to half of what is held,
// and ssthresh to the result, and never below minCwnd, two full buffers: one out
// and one filling. As NewReno does (RFC 6582),
// it does not reduce the window again until the node has accepted the bytes that
// were out to it when it last did, about one round trip: those requests were sent
// before the reduction, and their answers say nothing about it. Only the bytes
// out count, not the queue behind them, so a deep queue does not keep the window
// from coming down while it drains. Otherwise it is in
// congestion avoidance, with appropriate byte counting (RFC 3465): at ssthresh or
// above, cwnd grows by mss, one full buffer, for each cwnd of bytes the node
// accepts.
//
// A shard with no sealed buffer waiting is not held to the window, so that each
// shard may go on filling a buffer while its request is out, whatever the others on
// its node hold; see scheduler.nodeAdmits. It is not safe for concurrent use; the
// scheduler's lock guards it.
type holdWindow struct {
	// cwnd is the congestion window: the most bytes the bulk client may hold for
	// the node.
	cwnd int64
	// minCwnd is the least cwnd is reduced to, two of mss.
	minCwnd int64
	// maxCwnd is the most cwnd grows to, MaxMemoryBytes.
	maxCwnd int64
	// mss is a full buffer, the most one request carries.
	mss int64
	// bytesAcked counts the bytes accepted towards the next mss of growth.
	bytesAcked int64
	// acked is every byte the node has accepted.
	acked int64
	// recover is what acked must reach before the window is reduced again.
	recover int64
	// ssthresh is the slow start threshold. Below it cwnd grows by every byte the
	// node accepts; at or above it, by mss for each cwnd accepted.
	ssthresh int64
	// started is set once the window has left maxCwnd for its initial window; see
	// start.
	started bool
	// srtt is the smoothed time a request to the node takes; 0 until a request has
	// been answered.
	srtt time.Duration
}

// holdLoad is what the bulk client holds for a node when a request to it ends.
type holdLoad struct {
	// held is every byte held for the node: its open buffers, the sealed buffers
	// waiting to be sent, and the requests out to it.
	held int64
	// flight is the part of held out to the node.
	flight int64
}

// newHoldWindow returns a window that starts at maxCwnd and is kept between two of
// mss and maxCwnd.
func newHoldWindow(mss, maxCwnd int64) *holdWindow {
	return &holdWindow{cwnd: maxCwnd, minCwnd: min(2*mss, maxCwnd), maxCwnd: maxCwnd, mss: mss, ssthresh: maxCwnd}
}

// start sets the window to its initial window, iw bytes and no less than
// minCwnd, the first time it is called with iw above 0, and enters slow start.
// It does nothing to a window that has started, or that a signal has already
// reduced, or that is fixed.
func (w *holdWindow) start(iw int64) {
	if w.started || iw <= 0 || w.fixed() {
		return
	}
	w.started = true
	if w.cwnd < w.maxCwnd {
		return
	}
	w.cwnd = min(max(iw, w.minCwnd), w.maxCwnd)
}

// fixed reports whether the window never changes: its floor is its ceiling.
func (w *holdWindow) fixed() bool {
	return w.minCwnd >= w.maxCwnd
}

// admits reports whether n more bytes may be held for a node that holds held now.
// A window wide open admits anything, and leaves MaxMemoryBytes to hold Add back,
// as it does with its allowances for a shard that holds nothing; a node that holds
// nothing always takes one item, whatever its size.
func (w *holdWindow) admits(held, n int64) bool {
	return w.cwnd >= w.maxCwnd || held <= 0 || held+n <= w.cwnd
}

// ack records that the node accepted a request of n bytes that took rtt, after it
// waited sojourn in the bulk client, while load was held for the node. It reports
// whether the window was reduced.
func (w *holdWindow) ack(n int64, rtt, sojourn time.Duration, load holdLoad) bool {
	if rtt > 0 {
		if w.srtt == 0 {
			w.srtt = rtt
		} else {
			w.srtt = time.Duration(smooth(float64(w.srtt), float64(rtt)))
		}
	}

	n = max(n, 0)
	w.acked += n
	if w.fixed() {
		return false
	}
	if w.srtt > 0 && sojourn > w.srtt && w.reduce(load) {
		return true
	}

	if w.cwnd < w.ssthresh {
		w.cwnd = min(w.ssthresh, w.cwnd+n)

		return false
	}
	w.bytesAcked += n
	if w.bytesAcked >= w.cwnd {
		w.bytesAcked -= w.cwnd
		w.cwnd = min(w.maxCwnd, w.cwnd+w.mss)
	}

	return false
}

// rejected records that the node answered a request with a 429 while load was
// held for it, and reports whether the window was reduced.
func (w *holdWindow) rejected(load holdLoad) bool {
	return w.reduce(load)
}

// reduce sets the window to half of what is held, and no lower than minCwnd,
// unless the node has not yet accepted what was out to it when it was last
// reduced. A fixed window never changes.
func (w *holdWindow) reduce(load holdLoad) bool {
	if w.fixed() || w.acked < w.recover {
		return false
	}

	w.cwnd = max(w.minCwnd, min(load.held, w.cwnd)/2)
	w.ssthresh = w.cwnd
	w.started = true
	w.bytesAcked = 0
	w.recover = w.acked + load.flight

	return true
}
