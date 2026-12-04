// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchapi

import (
	"slices"
	"strconv"
	"strings"
)

// String returns the error on one line: its type and reason, the details the
// server adds for some types, such as the line and column of a parsing error
// or the limit a circuit breaker enforced, its caused_by chain, and the root
// causes that add something to it. The cause is often in the chain: a rejected
// document reports "failed to parse", and its caused_by says why.
//
// The format follows [opensearch.CausedBy.String]: "{type: T, reason: R,
// caused_by: {...}}". It leaves out stack_trace, header, failed_shards and
// suppressed, which the struct carries in full.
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
	writeStringField(&b, "index", e.Index)
	writeStringField(&b, "index_uuid", e.IndexUUID)
	writeStringField(&b, "shard", e.Shard)
	b.WriteByte('}')
	return b.String()
}

// writeTo writes e as String does, without the closing brace, so a type that
// embeds ErrorCause can add its own fields before closing it.
func (e *ErrorCause) writeTo(b *strings.Builder) {
	b.WriteString("{type: ")
	b.WriteString(e.Type)
	writeStringField(b, "reason", e.Reason)

	writeIntField(b, "line", e.Line)
	writeIntField(b, "col", e.Col)
	writeStringField(b, "phase", e.Phase)
	writeStringField(b, "node_id", e.NodeID)
	writeInt64Field(b, "bytes_wanted", e.BytesWanted)
	writeInt64Field(b, "bytes_limit", e.BytesLimit)
	writeStringField(b, "durability", e.Durability)
	writeIntField(b, "max_buckets", e.MaxBuckets)
	writeStringField(b, "limit_entity", e.LimitEntity)
	writeIntField(b, "response_limit", e.RespLimit)
	writeStringField(b, "lang", e.Lang)
	writeStringField(b, "script", e.Script)
	if e.Position != nil {
		writeIntField(b, "position.offset", e.Position.Offset)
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

func writeStringField(b *strings.Builder, name string, v *string) {
	if v != nil {
		b.WriteString(", ")
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(*v)
	}
}

func writeIntField(b *strings.Builder, name string, v *int) {
	if v != nil {
		b.WriteString(", ")
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(strconv.Itoa(*v))
	}
}

func writeInt64Field(b *strings.Builder, name string, v *int64) {
	if v != nil {
		b.WriteString(", ")
		b.WriteString(name)
		b.WriteString(": ")
		b.WriteString(strconv.FormatInt(*v, 10))
	}
}

// equalStringPtr reports whether a and b are both nil or point to equal values.
func equalStringPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
