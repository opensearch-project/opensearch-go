// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchapi

import (
	json "github.com/opensearch-project/opensearch-go/v5/internal/jsonx"
)

// UnmarshalJSON decodes a [ShardSearchFailure] from either shape the server
// writes into _shards.failures: a search failure names its shard with index,
// shard and node, and a write's replica failure with _index, _shard and _node.
//
// The spec types the _shards of a write response as ShardStatistics, whose
// failures are search failures, so the generated struct has only the search
// keys and a replica failure would decode with no index or node and shard 0.
// Fixing the spec here would retype Shards on the index, create, update and
// delete responses, a breaking change; decoding leniently avoids it. This
// method is a stopgap: delete it once the spec gives write responses their own
// _shards schema and the generator emits it.
//
// MarshalJSON is deliberately left alone, so a replica failure encodes with
// the search keys. ShardSearchFailure only ever arrives in a response, so the
// asymmetry is never observable on the wire.
func (s *ShardSearchFailure) UnmarshalJSON(data []byte) error {
	// alias is a defined type, so it carries none of ShardSearchFailure's
	// methods and decoding it does not recurse back into this one.
	type alias ShardSearchFailure
	tmp := struct {
		*alias
		WriteIndex *string `json:"_index"`
		WriteShard *int    `json:"_shard"`
		WriteNode  *string `json:"_node"`
	}{alias: (*alias)(s)}

	if err := json.Unmarshal(data, &tmp); err != nil {
		return err
	}

	// A failure carries one shape or the other, never both.
	if tmp.WriteIndex != nil {
		s.Index = tmp.WriteIndex
	}
	if tmp.WriteShard != nil {
		s.Shard = *tmp.WriteShard
	}
	if tmp.WriteNode != nil {
		s.Node = tmp.WriteNode
	}
	return nil
}
