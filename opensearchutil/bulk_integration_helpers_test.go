// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build integration && (core || opensearchutil)

package opensearchutil_test

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/opensearch-project/opensearch-go/v5/opensearchutil"
)

// bulkFailures counts the items a bulk client failed and keeps the message of
// the first one, which for a rejected item carries the cluster's chain of
// causes. It is safe for concurrent use, so one value can serve every item of
// a bulk client.
type bulkFailures struct {
	count atomic.Int64
	first atomic.Pointer[string]
}

// record notes err. Its signature fits BulkIndexerItem.OnError.
func (f *bulkFailures) record(_ context.Context, _ opensearchutil.BulkIndexerItem, err *opensearchutil.BulkError) {
	f.note(err)
}

// recordUnhandled notes err. Its signature fits BulkIndexerConfig.OnUnhandledError,
// which receives the failures of items that have no OnError of their own, as
// a *BulkError, and the bulk client's own errors.
func (f *bulkFailures) recordUnhandled(_ context.Context, err error) {
	f.note(err)
}

func (f *bulkFailures) note(err error) {
	f.count.Add(1)
	if f.first.Load() == nil {
		msg := err.Error()
		f.first.CompareAndSwap(nil, &msg)
	}
}

// Count returns the number of failures recorded.
func (f *bulkFailures) Count() int64 { return f.count.Load() }

// String returns a message for a failed assertion: the count and the first
// failure, or "" when there was none.
func (f *bulkFailures) String() string {
	first := f.first.Load()
	if first == nil {
		return ""
	}
	return fmt.Sprintf("%d items failed; first failure: %s", f.count.Load(), *first)
}
