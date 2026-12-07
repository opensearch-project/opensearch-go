// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !integration

package opensearchapi_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/v5/opensearchapi"
)

func TestErrorCauseString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		json string
		want string
	}{
		{
			name: "type and reason",
			json: `{"type":"index_not_found_exception","reason":"no such index [x]"}`,
			want: `{type: index_not_found_exception, reason: no such index [x]}`,
		},
		{
			name: "no reason",
			json: `{"type":"illegal_state_exception"}`,
			want: `{type: illegal_state_exception}`,
		},
		{
			name: "a caused_by chain, as a rejected bulk item reports it",
			json: `{"type":"mapper_parsing_exception","reason":"failed to parse",` +
				`"caused_by":{"type":"i_o_exception","reason":"Illegal unquoted character ((CTRL-CHAR, code 31))",` +
				`"caused_by":{"type":"stream_read_exception","reason":"at byte offset 10"}}}`,
			want: `{type: mapper_parsing_exception, reason: failed to parse, ` +
				`caused_by: {type: i_o_exception, reason: Illegal unquoted character ((CTRL-CHAR, code 31)), ` +
				`caused_by: {type: stream_read_exception, reason: at byte offset 10}}}`,
		},
		{
			name: "a root cause that repeats the error is left out",
			json: `{"type":"index_not_found_exception","reason":"no such index [x]",` +
				`"root_cause":[{"type":"index_not_found_exception","reason":"no such index [x]"}]}`,
			want: `{type: index_not_found_exception, reason: no such index [x]}`,
		},
		{
			name: "a root cause that adds something is kept",
			json: `{"type":"search_phase_execution_exception","reason":"all shards failed","phase":"query",` +
				`"root_cause":[{"type":"query_shard_exception","reason":"failed to create query"}]}`,
			want: `{type: search_phase_execution_exception, reason: all shards failed, phase: query, ` +
				`root_cause: [{type: query_shard_exception, reason: failed to create query}]}`,
		},
		{
			name: "parsing position",
			json: `{"type":"parsing_exception","reason":"unknown query [mtch]","line":1,"col":19}`,
			want: `{type: parsing_exception, reason: unknown query [mtch], line: 1, col: 19}`,
		},
		{
			name: "circuit breaker limits",
			json: `{"type":"circuit_breaking_exception","reason":"[parent] Data too large",` +
				`"bytes_wanted":1073741825,"bytes_limit":1073741824,"durability":"TRANSIENT"}`,
			want: `{type: circuit_breaking_exception, reason: [parent] Data too large, ` +
				`bytes_wanted: 1073741825, bytes_limit: 1073741824, durability: TRANSIENT}`,
		},
		{
			name: "a stack trace is left out",
			json: `{"type":"illegal_argument_exception","reason":"bad","stack_trace":"java.lang.IllegalArgumentException: bad\n\tat ..."}`,
			want: `{type: illegal_argument_exception, reason: bad}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var cause opensearchapi.ErrorCause
			require.NoError(t, json.Unmarshal([]byte(tt.json), &cause))

			require.Equal(t, tt.want, cause.String())
			require.Equal(t, tt.want, fmt.Sprint(cause), "a value formats with String")
			require.Equal(t, tt.want, fmt.Sprintf("%v", &cause), "a pointer formats with String")
		})
	}
}

// TestShardStoreExceptionString: the store exception keeps the index and shard
// it is about, which the String promoted from ErrorCause would drop.
func TestShardStoreExceptionString(t *testing.T) {
	t.Parallel()

	var exc opensearchapi.IndicesShardStoresShardStoreException
	require.NoError(t, json.Unmarshal([]byte(
		`{"type":"corrupt_index_exception","reason":"checksum failed","index":"logs","index_uuid":"Ab12","shard":"3"}`,
	), &exc))

	want := `{type: corrupt_index_exception, reason: checksum failed, index: logs, index_uuid: Ab12, shard: 3}`
	require.Equal(t, want, exc.String())
	require.Equal(t, want, fmt.Sprint(&exc))
}
