// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchapi

import (
	"fmt"
	"slices"
	"strings"
)

// String returns the error on one line: its type and reason, the details the
// server adds for some types, such as the line and column of a parsing error
// or the limit a circuit breaker enforced, its caused_by chain, and the root
// causes that add something to it. The cause is often in the chain: a rejected
// document reports "failed to parse", and its caused_by says why.
//
// The format follows [opensearch.CausedBy.String]: "{type: T, reason: R,
// caused_by: {...}}", except that a field the server did not send, reason
// included, is left out rather than written empty. Of position it writes only
// the offset, and it leaves out stack_trace, header, failed_shards, suppressed,
// script_stack and grouped, which the struct carries in full.
//
// String has a value receiver, so it applies to an ErrorCause held by value,
// as in [ShardFailure].Reason, as well as by pointer, as in
// [BulkRespItem].Error.
func (e ErrorCause) String() string {
	var b strings.Builder
	e.writeTo(&b)
	b.WriteByte('}')
	return b.String()
}

// String returns the store exception as [ErrorCause.String] does, with the
// index and shard it is about. Without it, the String promoted from the
// embedded ErrorCause would leave them out.
func (e IndicesShardStoresShardStoreException) String() string {
	var b strings.Builder
	e.writeTo(&b)
	writeField(&b, "index", e.Index)
	writeField(&b, "index_uuid", e.IndexUUID)
	writeField(&b, "shard", e.Shard)
	b.WriteByte('}')
	return b.String()
}

// writeTo writes e as String does, without the closing brace, so a type that
// embeds ErrorCause can add its own fields before closing it.
func (e *ErrorCause) writeTo(b *strings.Builder) {
	b.WriteString("{type: ")
	b.WriteString(e.Type)
	writeField(b, "reason", e.Reason)

	writeField(b, "line", e.Line)
	writeField(b, "col", e.Col)
	writeField(b, "phase", e.Phase)
	writeField(b, "node_id", e.NodeID)
	writeField(b, "bytes_wanted", e.BytesWanted)
	writeField(b, "bytes_limit", e.BytesLimit)
	writeField(b, "durability", e.Durability)
	writeField(b, "max_buckets", e.MaxBuckets)
	writeField(b, "limit_entity", e.LimitEntity)
	writeField(b, "response_limit", e.RespLimit)
	writeField(b, "lang", e.Lang)
	writeField(b, "script", e.Script)
	if e.Position != nil {
		writeField(b, "position.offset", e.Position.Offset)
	}

	if e.CausedBy != nil {
		b.WriteString(", caused_by: ")
		e.CausedBy.writeTo(b)
		b.WriteByte('}')
	}

	// The server repeats the top-level error as its own root cause when it has
	// no deeper one, which adds nothing to the line.
	roots := slices.DeleteFunc(slices.Clone(e.RootCause), func(r ErrorCause) bool {
		return r.Type == e.Type && equalStringPtr(r.Reason, e.Reason)
	})
	if len(roots) > 0 {
		b.WriteString(", root_cause: [")
		for i := range roots {
			if i > 0 {
				b.WriteString(", ")
			}
			roots[i].writeTo(b)
			b.WriteByte('}')
		}
		b.WriteByte(']')
	}
}

// writeField writes ", name: value" when v is set, and nothing when it is nil.
func writeField[T string | int | int64](b *strings.Builder, name string, v *T) {
	if v != nil {
		fmt.Fprintf(b, ", %s: %v", name, *v)
	}
}

// equalStringPtr reports whether a and b are both nil or point to equal values.
func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
