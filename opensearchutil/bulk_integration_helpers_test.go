// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build integration && (core || opensearchutil)

package opensearchutil_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/opensearch-project/opensearch-go/v5/opensearchutil"
)

// describeBulkError formats err for a test failure: its message and, for an item
// the cluster rejected, the item's whole error as the cluster sent it, caused_by
// chain included. The top-level reason of a rejection, such as "failed to
// parse", rarely names the cause, which sits in caused_by.
func describeBulkError(err *opensearchutil.BulkError) string {
	if err == nil {
		return "<nil>"
	}
	if err.Resp.Error == nil {
		return err.Error()
	}
	cause, marshalErr := json.Marshal(err.Resp.Error)
	if marshalErr != nil {
		return fmt.Sprintf("%s (error cause not encodable: %v)", err.Error(), marshalErr)
	}
	return fmt.Sprintf("%s: %s", err.Error(), cause)
}

// bulkFailures counts the items a bulk client failed and keeps the first one,
// formatted by describeBulkError while its callback runs. It is safe for
// concurrent use, so one value can serve every item of a bulk client.
type bulkFailures struct {
	count atomic.Int64
	first atomic.Pointer[string]
}

// record notes err. Its signature fits BulkIndexerItem.OnError.
func (f *bulkFailures) record(_ context.Context, _ opensearchutil.BulkIndexerItem, err *opensearchutil.BulkError) {
	f.count.Add(1)
	if f.first.Load() == nil {
		msg := describeBulkError(err)
		f.first.CompareAndSwap(nil, &msg)
	}
}

// recordUnhandled notes err. Its signature fits BulkIndexerConfig.OnUnhandledError,
// which receives the failures of items that have no OnError of their own, as
// a *BulkError, and the bulk client's own errors.
func (f *bulkFailures) recordUnhandled(ctx context.Context, err error) {
	if bulkErr := (*opensearchutil.BulkError)(nil); errors.As(err, &bulkErr) {
		f.record(ctx, opensearchutil.BulkIndexerItem{}, bulkErr)
		return
	}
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
