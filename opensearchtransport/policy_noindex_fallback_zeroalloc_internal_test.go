// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchtransport

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEvalNoKnownHolderZeroAlloc guards that a request for a name no
// connection is known to hold, which takes the no-index selection, allocates
// nothing, as on the rendezvous path.
//
// testing.AllocsPerRun is a process-wide allocation differential, so it is
// only sound in a binary where nothing else allocates concurrently with the
// measured closure; the !integration constraint keeps it out of the
// live-cluster binaries (see TestNewRequestEventZeroAlloc).
//
//nolint:paralleltest // testing.AllocsPerRun panics in a parallel test.
func TestEvalNoKnownHolderZeroAlloc(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector allocates on its own")
	}
	names := make([]string, 30)
	for i := range names {
		names[i] = fmt.Sprintf("n%02d", i)
	}
	for _, tc := range []struct{ kind, path string }{
		{"poolRouter", "/my-alias/_search"},
		{"IndexRouter", "/my-alias/_search"},
		{"DocRouter", "/my-alias/_doc/42"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			r := newFleetRouters(t, tc.kind, 1, names, nil)[0]
			req, err := http.NewRequest(http.MethodGet, tc.path, nil)
			require.NoError(t, err)
			ctx := t.Context()

			allocs := testing.AllocsPerRun(100, func() {
				_, _ = r.policy.Eval(ctx, req)
			})
			require.Zero(t, allocs, "%s allocated on the no-index path", tc.kind)
		})
	}
}
