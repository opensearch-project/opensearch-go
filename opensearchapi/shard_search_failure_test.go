// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchapi_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	json "github.com/opensearch-project/opensearch-go/v5/internal/jsonx"
	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

// TestShardSearchFailureDecodesBothShapes: a failure in _shards decodes with
// its index, shard and node whether the server wrote a search failure or a
// write's replica failure.
func TestShardSearchFailureDecodesBothShapes(t *testing.T) {
	t.Parallel()

	index, node := "logs", "node-2"
	tests := []struct {
		name string
		json string
		want opensearchapi.ShardSearchFailure
	}{
		{
			name: "search failure",
			json: `{"shard":3,"index":"logs","node":"node-2","reason":{"type":"query_shard_exception"}}`,
			want: opensearchapi.ShardSearchFailure{
				Index: &index, Shard: 3, Node: &node, Reason: opensearchapi.ErrorCause{Type: "query_shard_exception"},
			},
		},
		{
			name: "write replica failure, as ReplicationResponse.ShardInfo.Failure writes it",
			json: `{"_index":"logs","_shard":1,"_node":"node-2","reason":{"type":"node_disconnected_exception"},` +
				`"status":"INTERNAL_SERVER_ERROR","primary":false}`,
			want: opensearchapi.ShardSearchFailure{
				Index: &index, Shard: 1, Node: &node, Reason: opensearchapi.ErrorCause{Type: "node_disconnected_exception"},
			},
		},
		{
			name: "write replica failure with a null node",
			json: `{"_index":"logs","_shard":1,"_node":null,"reason":{"type":"node_disconnected_exception"}}`,
			want: opensearchapi.ShardSearchFailure{
				Index: &index, Shard: 1, Reason: opensearchapi.ErrorCause{Type: "node_disconnected_exception"},
			},
		},
		{
			name: "no location keys",
			json: `{"reason":{"type":"node_disconnected_exception"}}`,
			want: opensearchapi.ShardSearchFailure{Reason: opensearchapi.ErrorCause{Type: "node_disconnected_exception"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got opensearchapi.ShardSearchFailure
			require.NoError(t, json.Unmarshal([]byte(tt.json), &got))
			require.Equal(t, tt.want, got)
		})
	}
}

// TestWriteShardFailuresNamesReplica: a write response whose replica failed
// yields a ShardFailureError whose message names the failed replica's index,
// shard and node, decoded from the keys the server writes.
func TestWriteShardFailuresNamesReplica(t *testing.T) {
	t.Parallel()

	const body = `{"_index":"logs","_id":"1","_version":1,"result":"created","_seq_no":0,"_primary_term":1,` +
		`"_shards":{"total":2,"successful":1,"failed":1,"failures":[{"_index":"logs","_shard":1,"_node":"node-2",` +
		`"reason":{"type":"node_disconnected_exception","reason":"disconnected"},"status":"INTERNAL_SERVER_ERROR","primary":false}]}}`

	var resp opensearchapi.IndexResp
	require.NoError(t, json.Unmarshal([]byte(body), &resp))

	err := resp.WriteShardFailures()
	require.NotNil(t, err)
	require.Equal(t,
		"index had shard failures: 1/2 shards failed; first failure: index logs, shard 1, node node-2: "+
			"{type: node_disconnected_exception, reason: disconnected}",
		err.Error())
}
