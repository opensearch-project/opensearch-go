// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/renameio/v2/maybe"
	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

func TestExtractOperations(t *testing.T) {
	t.Parallel()

	spec := buildTestSpec(t)

	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, nil, VersionRange{})
	require.NoError(t, err)
	require.NotEmpty(t, ops)

	// Should have at least cluster.health and indices.refresh.
	groupNames := make(map[string]bool)
	for _, op := range ops {
		groupNames[op.Group] = true
	}
	require.True(t, groupNames["cluster.health"])
	require.True(t, groupNames["indices.refresh"])
}

func TestExtractOperations_Filter(t *testing.T) {
	t.Parallel()

	spec := buildTestSpec(t)

	filter := map[string]bool{"cluster.health": true}
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, filter, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.Equal(t, "cluster.health", ops[0].Group)
}

func TestExtractOperations_SkipsIgnorable(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithIgnorable(t)

	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, nil, VersionRange{})
	require.NoError(t, err)

	for _, op := range ops {
		require.NotEqual(t, "ignorable.endpoint", op.Group)
	}
}

func TestBuildAPIOperation_Metadata(t *testing.T) {
	t.Parallel()

	spec := buildTestSpec(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"cluster.health": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	op := ops[0]
	require.Equal(t, "ClusterHealth", op.TypePrefix)
	require.Equal(t, "ClusterHealthPath", op.PathBuilderName)
	require.Equal(t, []string{http.MethodGet}, op.HTTPMethods)
	require.Contains(t, op.PrimaryPath, "/_cluster/health")
	require.Equal(t, "Returns cluster health.", op.Description)
	require.Equal(t, "1.0", op.VersionAdded)
	require.False(t, op.Deprecated)
	require.False(t, op.HasBody)
}

func TestBuildAPIOperation_WithBody(t *testing.T) {
	t.Parallel()

	spec := buildTestSpec(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"indices.refresh": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	op := ops[0]
	require.Equal(t, "IndicesRefresh", op.TypePrefix)
	require.Equal(t, []string{http.MethodPost}, op.HTTPMethods)
}

func TestBuildAPIOperation_Deprecated(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithDeprecated(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"old.api": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	op := ops[0]
	require.True(t, op.Deprecated)
	require.Equal(t, "Use new.api instead.", op.DeprecationMsg)
	require.Equal(t, "2.0", op.VersionDeprecated)
}

func TestBuildAPIOperation_PathFields(t *testing.T) {
	t.Parallel()

	spec := buildTestSpec(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"indices.refresh": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	op := ops[0]
	require.Len(t, op.PathFields, 1)
	// The array-capable "index" path parameter is pluralized to Indices.
	require.Equal(t, "Indices", op.PathFields[0].GoName)
	require.True(t, op.PathFields[0].IsList)
}

func TestBuildAPIOperation_QueryParams(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithQueryParams(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"search": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	op := ops[0]
	require.NotEmpty(t, op.QueryParams)

	paramMap := make(map[string]apiQueryParam)
	for _, p := range op.QueryParams {
		paramMap[p.ParamName] = p
	}

	// Boolean param.
	require.True(t, paramMap["allow_partial_results"].IsBool)
	require.Equal(t, "*bool", paramMap["allow_partial_results"].GoType)

	// Integer param whose 0 is meaningful for this operation (search size=0
	// returns aggregations with no hits) is promoted to *int so the != 0
	// emission guard cannot drop a deliberate 0.
	require.True(t, paramMap["size"].IsInt)
	require.Equal(t, "*int", paramMap["size"].GoType)

	// Integer param whose 0 is NOT meaningful stays a plain int (not in the
	// per-operation allowlist).
	require.True(t, paramMap["terminate_after"].IsInt)
	require.Equal(t, "int", paramMap["terminate_after"].GoType)

	// OpenAPI number (not integer) is float64. min_score=0 is not in the
	// zero-meaningful allowlist, so the value type keeps the != 0 guard.
	require.True(t, paramMap["min_score"].IsFloat)
	require.False(t, paramMap["min_score"].IsInt)
	require.Equal(t, "float64", paramMap["min_score"].GoType)

	// Duration param (non-shared; timeout is now a shared param).
	require.True(t, paramMap["scroll"].IsDuration)
	require.Equal(t, "time.Duration", paramMap["scroll"].GoType)

	// List param.
	require.True(t, paramMap["expand_wildcards"].IsList)
	require.Equal(t, "[]string", paramMap["expand_wildcards"].GoType)

	// Global params should be excluded.
	_, hasPretty := paramMap["pretty"]
	require.False(t, hasPretty)

	// Shared timeout params should be excluded.
	_, hasTimeout := paramMap["timeout"]
	require.False(t, hasTimeout)
}

func TestBuildAPIOperation_ZeroMeaningfulFloatParam(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithRequestsPerSecond(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"reindex": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	paramMap := make(map[string]apiQueryParam)
	for _, p := range ops[0].QueryParams {
		paramMap[p.ParamName] = p
	}

	// requests_per_second=0 is the documented pause value, so the number
	// param is promoted to *float64 rather than dropping 0 under != 0.
	require.True(t, paramMap["requests_per_second"].IsFloat)
	require.False(t, paramMap["requests_per_second"].IsInt)
	require.Equal(t, "*float64", paramMap["requests_per_second"].GoType)
}

func TestBuildAPIOperation_VersionZeroMeaningful(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithVersionParam(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, nil, VersionRange{})
	require.NoError(t, err)

	byGroup := make(map[string]*apiOperation, len(ops))
	for i := range ops {
		byGroup[ops[i].Group] = &ops[i]
	}

	paramNamed := func(t *testing.T, op *apiOperation, name string) apiQueryParam {
		t.Helper()
		require.NotNil(t, op)
		for _, p := range op.QueryParams {
			if p.ParamName == name {
				return p
			}
		}
		t.Fatalf("query param %q not found on %q", name, op.Group)
		return apiQueryParam{}
	}

	tests := []struct {
		name       string
		group      string
		wantIsInt  bool
		wantIsBool bool
		wantGoType string
	}{
		{"index version is *int", "index", true, false, "*int"},
		{"search version stays *bool", "search", false, true, "*bool"},
		{"unlisted operation keeps version as int", "foo.bar", true, false, "int"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := paramNamed(t, byGroup[tt.group], "version")
			require.Equal(t, tt.wantIsInt, p.IsInt)
			require.Equal(t, tt.wantIsBool, p.IsBool)
			require.Equal(t, tt.wantGoType, p.GoType)
		})
	}
}

func TestIsGlobalParam(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want bool
	}{
		{"pretty", true},
		{"human", true},
		{"error_trace", true},
		{"source", true},
		{"filter_path", true},
		// Declared per operation in the spec, not globally.
		{"format", false},
		{"help", false},
		{"v", false},
		{"s", false},
		{"h", false},
		{"timeout", true},
		{"cluster_manager_timeout", true},
		{"master_timeout", true},
		{"index", false},
		{"level", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isGlobalParam(tt.name))
		})
	}
}

func TestClassifyParamSchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		schema     *openapi3.Schema
		ref        *openapi3.ParameterRef
		wantType   string
		isDuration bool
		isBool     bool
		isList     bool
		isInt      bool
		isFloat    bool
	}{
		{
			name:   "string type",
			schema: &openapi3.Schema{Type: &openapi3.Types{"string"}},
			ref:    &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
		},
		{
			name:   "boolean type",
			schema: &openapi3.Schema{Type: &openapi3.Types{"boolean"}},
			ref:    &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isBool: true,
		},
		{
			name:   "integer type",
			schema: &openapi3.Schema{Type: &openapi3.Types{"integer"}},
			ref:    &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isInt:  true,
		},
		{
			name:    "number type",
			schema:  &openapi3.Schema{Type: &openapi3.Types{"number"}},
			ref:     &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isFloat: true,
		},
		{
			name:    "number type with float format",
			schema:  &openapi3.Schema{Type: &openapi3.Types{"number"}, Format: "float"},
			ref:     &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isFloat: true,
		},
		{
			name:    "number type with double format",
			schema:  &openapi3.Schema{Type: &openapi3.Types{"number"}, Format: "double"},
			ref:     &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isFloat: true,
		},
		{
			name:   "array type",
			schema: &openapi3.Schema{Type: &openapi3.Types{"array"}},
			ref:    &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isList: true,
		},
		{
			name:   "oneOf with array",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Value: &openapi3.Schema{Type: &openapi3.Types{"array"}}}}},
			ref:    &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isList: true,
		},
		{
			name:       "duration via pattern",
			schema:     &openapi3.Schema{Pattern: "([0-9]+)(?:d|h|m|s|ms|micros|nanos)"},
			ref:        &openapi3.ParameterRef{Value: &openapi3.Parameter{}},
			isDuration: true,
		},
		{
			name:   "duration via ref",
			schema: &openapi3.Schema{},
			ref: &openapi3.ParameterRef{Value: &openapi3.Parameter{
				Schema: &openapi3.SchemaRef{Ref: "#/components/schemas/Duration"},
			}},
			isDuration: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cls := classifyParamSchema(tt.schema, tt.ref)

			require.Equal(t, tt.isDuration, cls.isDuration, "isDuration")
			require.Equal(t, tt.isBool, cls.isBool, "isBool")
			require.Equal(t, tt.isList, cls.isList, "isList")
			require.Equal(t, tt.isInt, cls.isInt, "isInt")
			require.Equal(t, tt.isFloat, cls.isFloat, "isFloat")

			switch {
			case tt.isDuration:
				require.Equal(t, "time.Duration", cls.goType)
			case tt.isBool:
				require.Equal(t, "*bool", cls.goType)
			case tt.isInt:
				require.Equal(t, "int", cls.goType)
			case tt.isFloat:
				require.Equal(t, "float64", cls.goType)
			case tt.isList:
				require.Equal(t, "[]string", cls.goType)
			default:
				require.Equal(t, "string", cls.goType)
			}
		})
	}
}

func TestIsDurationSchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		schema *openapi3.Schema
		ref    *openapi3.ParameterRef
		want   bool
	}{
		{
			name:   "nanos pattern",
			schema: &openapi3.Schema{Pattern: "([0-9]+)(?:nanos|ms|s|m|h)"},
			ref:    nil,
			want:   true,
		},
		{
			name:   "no pattern",
			schema: &openapi3.Schema{},
			ref:    nil,
			want:   false,
		},
		{
			name:   "Duration ref",
			schema: &openapi3.Schema{},
			ref: &openapi3.ParameterRef{Value: &openapi3.Parameter{
				Schema: &openapi3.SchemaRef{Ref: "#/components/schemas/Duration"},
			}},
			want: true,
		},
		{
			name:   "non-Duration ref",
			schema: &openapi3.Schema{},
			ref: &openapi3.ParameterRef{Value: &openapi3.Parameter{
				Schema: &openapi3.SchemaRef{Ref: "#/components/schemas/SomeOther"},
			}},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isDurationSchema(tt.schema, tt.ref))
		})
	}
}

func TestHasOneOfType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		schema   *openapi3.Schema
		typeName string
		want     bool
	}{
		{
			name:     "oneOf match",
			schema:   &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Value: &openapi3.Schema{Type: &openapi3.Types{"array"}}}}},
			typeName: "array",
			want:     true,
		},
		{
			name:     "anyOf match",
			schema:   &openapi3.Schema{AnyOf: openapi3.SchemaRefs{{Value: &openapi3.Schema{Type: &openapi3.Types{"string"}}}}},
			typeName: "string",
			want:     true,
		},
		{
			name:     "no match",
			schema:   &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Value: &openapi3.Schema{Type: &openapi3.Types{"boolean"}}}}},
			typeName: "array",
			want:     false,
		},
		{
			name:     "empty schema",
			schema:   &openapi3.Schema{},
			typeName: "array",
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, hasOneOfType(tt.schema, tt.typeName))
		})
	}
}

// --- Test helper spec builders ---

func buildTestSpec(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_cluster/health": map[string]any{
				"get": map[string]any{
					"x-operation-group": "cluster.health",
					"x-version-added":   "1.0",
					"description":       "Returns cluster health.",
					"responses":         map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
			"/{index}/_refresh": map[string]any{
				"post": map[string]any{
					"x-operation-group": "indices.refresh",
					"x-version-added":   "1.0",
					"parameters": []any{
						map[string]any{
							"name":   "index",
							"in":     "path",
							"schema": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						},
					},
					"responses": map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func buildTestSpecWithIgnorable(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_cluster/health": map[string]any{
				"get": map[string]any{
					"x-operation-group": "cluster.health",
					"responses":         map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
			"/_ignorable": map[string]any{
				"get": map[string]any{
					"x-operation-group": "ignorable.endpoint",
					"x-ignorable":       true,
					"responses":         map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func buildTestSpecWithDeprecated(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_old": map[string]any{
				"get": map[string]any{
					"x-operation-group":     "old.api",
					"x-version-added":       "1.0",
					"x-version-deprecated":  "2.0",
					"x-deprecation-message": "Use new.api instead.",
					"deprecated":            true,
					"responses":             map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func TestBuildAPIOperation_PathFieldUnion(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithMultipleVariants(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"indices.refresh": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	op := ops[0]
	require.Len(t, op.PathFields, 1)
	// The array-capable "index" path parameter is pluralized to Indices.
	require.Equal(t, "Indices", op.PathFields[0].GoName)
	require.True(t, op.PathFields[0].IsList)
}

func TestBuildAPIOperation_ResponseRef(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithResponseSchema(t)
	//nolint:dogsled // test only cares about ops + err
	ops, _, _, _, err := extractOperations(spec, map[string]bool{"cluster.health": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	require.Equal(t, ir.RootKey("cluster.health___HealthResponseBody"), ops[0].ResponseRef)
}

func TestPopulateResponseTypes(t *testing.T) {
	t.Parallel()

	spec := buildTestSpecWithResponseSchema(t)
	ops, loadedSpec, _, _, err := extractOperations(spec, map[string]bool{"cluster.health": true}, VersionRange{})
	require.NoError(t, err)
	require.Len(t, ops, 1)

	registry := newTypeRegistry(opensearchAPIPkgName)
	populateResponseTypes(ops, loadedSpec, registry, VersionRange{})

	require.NotEmpty(t, ops[0].RespFields)

	fieldMap := make(map[string]goField)
	for _, f := range ops[0].RespFields {
		fieldMap[f.JSONName] = f
	}
	require.Equal(t, "string", fieldMap["cluster_name"].GoType)
	require.Equal(t, "string", fieldMap["status"].GoType)
	require.Equal(t, "*bool", fieldMap["timed_out"].GoType)
}

func buildTestSpecWithMultipleVariants(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_refresh": map[string]any{
				"post": map[string]any{
					"x-operation-group": "indices.refresh",
					"x-version-added":   "1.0",
					"responses":         map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
			"/{index}/_refresh": map[string]any{
				"post": map[string]any{
					"x-operation-group": "indices.refresh",
					"x-version-added":   "1.0",
					"parameters": []any{
						map[string]any{
							"name":   "index",
							"in":     "path",
							"schema": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						},
					},
					"responses": map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func buildTestSpecWithResponseSchema(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_cluster/health": map[string]any{
				"get": map[string]any{
					"x-operation-group": "cluster.health",
					"x-version-added":   "1.0",
					"description":       "Returns cluster health.",
					"responses": map[string]any{
						"200": map[string]any{
							"description": "OK",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"$ref": "#/components/schemas/cluster.health___HealthResponseBody",
									},
								},
							},
						},
					},
				},
			},
		},
		"components": map[string]any{
			"schemas": map[string]any{
				"cluster.health___HealthResponseBody": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"cluster_name":    map[string]any{"type": "string"},
						"status":          map[string]any{"type": "string"},
						"timed_out":       map[string]any{"type": "boolean"},
						"number_of_nodes": map[string]any{"type": "integer"},
					},
					"required": []any{"cluster_name", "status"},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func buildTestSpecWithQueryParams(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_search": map[string]any{
				"post": map[string]any{
					"x-operation-group": "search",
					"x-version-added":   "1.0",
					"parameters": []any{
						map[string]any{
							"name":   "allow_partial_results",
							"in":     "query",
							"schema": map[string]any{"type": "boolean"},
						},
						map[string]any{
							"name":   "size",
							"in":     "query",
							"schema": map[string]any{"type": "integer"},
						},
						map[string]any{
							"name":   "terminate_after",
							"in":     "query",
							"schema": map[string]any{"type": "integer"},
						},
						map[string]any{
							"name": "timeout",
							"in":   "query",
							"schema": map[string]any{
								"type":        "string",
								"pattern":     "([0-9]+)(?:d|h|m|s|ms|micros|nanos)",
								"x-data-type": "time",
							},
						},
						map[string]any{
							"name": "scroll",
							"in":   "query",
							"schema": map[string]any{
								"type":        "string",
								"pattern":     "([0-9]+)(?:d|h|m|s|ms|micros|nanos)",
								"x-data-type": "time",
							},
						},
						map[string]any{
							"name": "expand_wildcards",
							"in":   "query",
							"schema": map[string]any{
								"oneOf": []any{
									map[string]any{"type": "string"},
									map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
								},
							},
						},
						map[string]any{
							"name":   "pretty",
							"in":     "query",
							"schema": map[string]any{"type": "boolean"},
						},
						map[string]any{
							"name":   "min_score",
							"in":     "query",
							"schema": map[string]any{"type": "number", "format": "float"},
						},
					},
					"requestBody": map[string]any{
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{"type": "object"},
							},
						},
					},
					"responses": map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func buildTestSpecWithRequestsPerSecond(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_reindex": map[string]any{
				"post": map[string]any{
					"x-operation-group": "reindex",
					"x-version-added":   "1.0",
					"parameters": []any{
						map[string]any{
							"name":   "requests_per_second",
							"in":     "query",
							"schema": map[string]any{"type": "number", "format": "float"},
						},
					},
					"responses": map[string]any{"200": map[string]any{"description": "OK"}},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

func buildTestSpecWithVersionParam(t *testing.T) string {
	t.Helper()
	intVersion := map[string]any{
		"name":   "version",
		"in":     "query",
		"schema": map[string]any{"type": "integer"},
	}
	op := func(group string, params []any) map[string]any {
		return map[string]any{
			"post": map[string]any{
				"x-operation-group": group,
				"x-version-added":   "1.0",
				"parameters":        params,
				"responses":         map[string]any{"200": map[string]any{"description": "OK"}},
			},
		}
	}
	spec := map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/{index}/_doc/{id}": op("index", []any{intVersion}),
			"/_search": op("search", []any{
				map[string]any{
					"name":   "version",
					"in":     "query",
					"schema": map[string]any{"type": "boolean"},
				},
			}),
			"/_foo": op("foo.bar", []any{intVersion}),
		},
	}
	return writeTestSpec(t, spec)
}

func writeTestSpec(t *testing.T, spec map[string]any) string {
	t.Helper()
	data, err := json.Marshal(spec)
	require.NoError(t, err)

	path := t.TempDir() + "/spec.json"
	require.NoError(t, maybe.WriteFile(path, data, 0o600))
	return path
}

// buildTestSpecWithRawMessageFixes builds a spec exercising the two
// json.RawMessage generator fixes end to end:
//
//   - cat.things: a response field typed as the OpenAPI 3.1 nullable form
//     ["null","string"], which must resolve to a typed (pointer) field rather
//     than json.RawMessage.
//   - alias.get: a response whose component schema is a bare $ref alias to a
//     real object schema, which must resolve through the alias to a typed
//     struct rather than degrading the whole response to raw.
func buildTestSpecWithRawMessageFixes(t *testing.T) string {
	t.Helper()
	spec := map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			"/_cat/things": map[string]any{
				"get": map[string]any{
					"x-operation-group": "cat.things",
					"x-version-added":   "1.0",
					"description":       "Nullable-scalar response field.",
					"responses": map[string]any{
						"200": map[string]any{
							"description": "OK",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"$ref": "#/components/schemas/cat.things___ThingsResponse",
									},
								},
							},
						},
					},
				},
			},
			"/_alias/thing": map[string]any{
				"get": map[string]any{
					"x-operation-group": "alias.get",
					"x-version-added":   "1.0",
					"description":       "Bare-$ref alias response.",
					"responses": map[string]any{
						"200": map[string]any{
							"description": "OK",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"$ref": "#/components/schemas/alias._common___AliasResponse",
									},
								},
							},
						},
					},
				},
			},
			"/_enum/thing": map[string]any{
				"get": map[string]any{
					"x-operation-group": "enum.get",
					"x-version-added":   "1.0",
					"description":       "x-enum-name string field.",
					"responses": map[string]any{
						"200": map[string]any{
							"description": "OK",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"$ref": "#/components/schemas/enum.get___EnumResponse",
									},
								},
							},
						},
					},
				},
			},
		},
		"components": map[string]any{
			"schemas": map[string]any{
				// Nullable-scalar field: ["null","string"].
				"cat.things___ThingsResponse": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"docs_count": map[string]any{"type": []any{"null", "string"}},
					},
				},
				// Bare-$ref alias chain: AliasResponse -> AliasResponseBase (object).
				"alias._common___AliasResponse": map[string]any{
					"$ref": "#/components/schemas/alias._common___AliasResponseBase",
				},
				"alias._common___AliasResponseBase": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"acknowledged": map[string]any{"type": "boolean"},
					},
				},
				// x-enum-name string field: opts into a string-backed enum type.
				"enum.get___EnumResponse": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"status": map[string]any{
							"type":        "string",
							"x-enum-name": "RestStatus",
							"enum":        []any{"OK", "NOT_FOUND"},
						},
					},
				},
			},
		},
	}
	return writeTestSpec(t, spec)
}

// TestRawMessageFixes_EndToEnd drives the full extract -> populate pipeline and
// asserts the two json.RawMessage fixes produce typed Resp structs end to end:
// the nullable-scalar field becomes a typed (pointer) field, and the bare-$ref
// alias response resolves to its target struct. Both previously degraded to
// json.RawMessage / RespShapeRaw.
func TestRawMessageFixes_EndToEnd(t *testing.T) {
	t.Parallel()

	specPath := buildTestSpecWithRawMessageFixes(t)
	ops, spec, _, _, err := extractOperations(specPath, nil, VersionRange{})
	require.NoError(t, err)

	registry := newTypeRegistry(opensearchAPIPkgName)
	populateResponseTypes(ops, spec, registry, VersionRange{})

	byGroup := make(map[string]*apiOperation, len(ops))
	for i := range ops {
		byGroup[ops[i].Group] = &ops[i]
	}

	t.Run("nullable scalar field is typed, not raw", func(t *testing.T) {
		t.Parallel()
		op := byGroup["cat.things"]
		require.NotNil(t, op)
		require.NotEqual(t, ir.RespShapeRaw, op.RespShape, "response must not degrade to raw")
		require.NotEmpty(t, op.RespFields, "response struct must have fields")

		var docs *goField
		for i := range op.RespFields {
			if op.RespFields[i].JSONName == "docs_count" {
				docs = &op.RespFields[i]
			}
		}
		require.NotNil(t, docs, "docs_count field must be present")
		// ["null","string"] -> nullable string -> *string, not json.RawMessage.
		require.Equal(t, "*string", docs.GoType)
		require.True(t, docs.IsPointer)
		require.NotContains(t, docs.GoType, "json.RawMessage")
	})

	t.Run("bare-$ref alias response resolves to typed struct", func(t *testing.T) {
		t.Parallel()
		op := byGroup["alias.get"]
		require.NotNil(t, op)
		// ResponseRef must have been resolved through the alias to the terminal.
		require.Equal(t, ir.RootKey("alias._common___AliasResponseBase"), op.ResponseRef)
		require.NotEqual(t, ir.RespShapeRaw, op.RespShape, "response must not degrade to raw")
		require.NotEmpty(t, op.RespFields, "aliased response struct must have fields")

		var acked *goField
		for i := range op.RespFields {
			if op.RespFields[i].JSONName == "acknowledged" {
				acked = &op.RespFields[i]
			}
		}
		require.NotNil(t, acked, "acknowledged field must come through the alias")
		require.Equal(t, "*bool", acked.GoType)
	})

	t.Run("x-enum-name string field becomes a registered enum type", func(t *testing.T) {
		t.Parallel()
		op := byGroup["enum.get"]
		require.NotNil(t, op)
		require.NotEqual(t, ir.RespShapeRaw, op.RespShape, "response must not degrade to raw")

		var status *goField
		for i := range op.RespFields {
			if op.RespFields[i].JSONName == "status" {
				status = &op.RespFields[i]
			}
		}
		require.NotNil(t, status, "status field must be present")
		// type:string + x-enum-name -> *RestStatus, not json.RawMessage or *string.
		require.Equal(t, "*RestStatus", status.GoType)
		require.NotContains(t, status.GoType, "json.RawMessage")

		enumType, ok := registry.lookup(ir.RootKey("_common___RestStatus"))
		require.True(t, ok, "RestStatus enum type must be registered")
		require.True(t, enumType.IsEnum)
		require.Equal(t, []string{"OK", "NOT_FOUND"}, enumType.EnumValues)
	})
}

// buildTestSpecWithUnregisteredResponses builds a spec whose responses do not
// register as named structs, exercising the classifyRespShape fallback paths:
//
//   - shapeless.get: response is a bare `type: object` with no properties and no
//     additionalProperties -> legitimately RespShapeRaw (e.g. SQLStats-style).
//   - mapresp.get: response is `type: object` with additionalProperties and no
//     named properties -> RespShapeMap.
//   - arrayresp.get: response is `type: array` -> RespShapeArray.
func buildTestSpecWithUnregisteredResponses(t *testing.T) string {
	t.Helper()
	resp := func(schema map[string]any) map[string]any {
		return map[string]any{
			"200": map[string]any{
				"description": "OK",
				"content":     map[string]any{"application/json": map[string]any{"schema": schema}},
			},
		}
	}
	op := func(group string, responses map[string]any) map[string]any {
		return map[string]any{
			"get": map[string]any{
				"x-operation-group": group,
				"x-version-added":   "1.0",
				"description":       group,
				"responses":         responses,
			},
		}
	}
	spec := map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": "Test", "version": "1.0.0"},
		"paths": map[string]any{
			// Inline shapeless object: no properties, no additionalProperties.
			"/_shapeless": op("shapeless.get", resp(map[string]any{"type": "object"})),
			// Inline map: additionalProperties, no named properties.
			"/_mapresp": op("mapresp.get", resp(map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "string"},
			})),
			// Inline array.
			"/_arrayresp": op("arrayresp.get", resp(map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			})),
		},
	}
	return writeTestSpec(t, spec)
}

// TestClassifyRespShape pins the response-shape fallback for operations whose
// response is not a registered struct. It guards the json.RawMessage work: a
// genuinely shapeless response must classify as RespShapeRaw (not be
// accidentally over-typed), while map and array responses classify as their
// respective shapes. The cases are resolved from a real spec so the schema the
// classifier sees matches what the pipeline produces.
func TestClassifyRespShape(t *testing.T) {
	t.Parallel()

	specPath := buildTestSpecWithUnregisteredResponses(t)
	ops, spec, _, _, err := extractOperations(specPath, nil, VersionRange{})
	require.NoError(t, err)

	byGroup := make(map[string]*apiOperation, len(ops))
	for i := range ops {
		byGroup[ops[i].Group] = &ops[i]
	}

	registry := newTypeRegistry(opensearchAPIPkgName)

	tests := []struct {
		name  string
		group string
		want  ir.RespShape
	}{
		{name: "shapeless object stays raw", group: "shapeless.get", want: ir.RespShapeRaw},
		{name: "additionalProperties is map", group: "mapresp.get", want: ir.RespShapeMap},
		{name: "array response is array", group: "arrayresp.get", want: ir.RespShapeArray},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			op := byGroup[tt.group]
			require.NotNil(t, op, "operation %q must exist", tt.group)
			// Call the classifier directly: it is reached for any response that
			// does not resolve to a registered struct.
			classifyRespShape(op, spec, registry)
			require.Equal(t, tt.want, op.RespShape)
		})
	}
}

// TestExtractOperations_PutChoice runs the PUT/POST decision through a spec
// file, so the result reaches the apiOperation and a refusal fails
// extractOperations.
func TestExtractOperations_PutChoice(t *testing.T) {
	t.Parallel()

	pathOp := func(params ...string) map[string]any {
		ps := make([]any, 0, len(params))
		for _, p := range params {
			ps = append(ps, map[string]any{"name": p, "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
		}
		return map[string]any{
			"x-operation-group": "test.op",
			"x-version-added":   "1.0",
			"parameters":        ps,
			"responses":         map[string]any{"200": map[string]any{"description": "OK"}},
		}
	}

	tests := []struct {
		name        string
		paths       map[string]any
		wantMethods []string
		wantConds   []ir.PathCaseCondition
		wantErr     string
	}{
		{
			name: "every path allows PUT",
			paths: map[string]any{
				"/_scripts/{id}": map[string]any{"post": pathOp("id"), "put": pathOp("id")},
			},
			wantMethods: []string{http.MethodPut, http.MethodPost},
		},
		{
			name: "PUT only with the id",
			paths: map[string]any{
				"/{index}/_doc":      map[string]any{"post": pathOp("index")},
				"/{index}/_doc/{id}": map[string]any{"post": pathOp("index", "id"), "put": pathOp("index", "id")},
			},
			wantMethods: []string{http.MethodPost, http.MethodPut},
			wantConds:   []ir.PathCaseCondition{{Field: "ID"}},
		},
		{
			name: "no field distinguishes the PUT paths",
			paths: map[string]any{
				"/{index}/_a": map[string]any{"post": pathOp("index")},
				"/{index}/_b": map[string]any{"put": pathOp("index")},
			},
			wantErr: `"test.op": some paths allow PUT and others are POST-only`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			spec := writeTestSpec(t, map[string]any{
				"openapi": "3.0.3",
				"info":    map[string]any{"title": "Test", "version": "1.0.0"},
				"paths":   tt.paths,
			})
			ops, _, _, _, err := extractOperations(spec, map[string]bool{"test.op": true}, VersionRange{})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, ops, 1)
			require.Equal(t, tt.wantMethods, ops[0].HTTPMethods)
			require.Equal(t, tt.wantConds, ops[0].PutOnlyPathFields)
		})
	}
}

func TestResolvePut(t *testing.T) {
	t.Parallel()

	type variant struct{ method, url string }
	pathParams := func(url string) openapi3.Parameters {
		matches := pathParamRE.FindAllStringSubmatch(url, -1)
		params := make(openapi3.Parameters, 0, len(matches))
		for _, m := range matches {
			params = append(params, &openapi3.ParameterRef{Value: openapi3.NewPathParameter(m[1])})
		}
		return params
	}

	tests := []struct {
		name        string
		variants    []variant
		methods     []string
		isNDJSON    bool
		wantMethods []string
		wantConds   []ir.PathCaseCondition
		wantErr     bool
	}{
		{
			name:        "every path allows PUT",
			variants:    []variant{{"POST", "/_scripts/{id}"}, {"PUT", "/_scripts/{id}"}},
			methods:     []string{http.MethodPost, http.MethodPut},
			wantMethods: []string{http.MethodPut, http.MethodPost},
		},
		{
			name: "PUT only on paths with a distinguishing field",
			variants: []variant{
				{"POST", "/{index}/_doc"},
				{"POST", "/{index}/_doc/{id}"},
				{"PUT", "/{index}/_doc/{id}"},
			},
			methods:     []string{http.MethodPost, http.MethodPut},
			wantMethods: []string{http.MethodPost, http.MethodPut},
			wantConds:   []ir.PathCaseCondition{{Field: "ID"}},
		},
		{
			name: "field on only some PUT paths does not distinguish them",
			variants: []variant{
				{"POST", "/{index}/_c"},
				{"PUT", "/_b/{x}/{id}"},
				{"PUT", "/{index}/_a/{id}"},
			},
			methods:     []string{http.MethodPost, http.MethodPut},
			wantMethods: []string{http.MethodPost, http.MethodPut},
			wantConds:   []ir.PathCaseCondition{{Field: "ID"}},
		},
		{
			name: "no field distinguishes the PUT paths",
			variants: []variant{
				{"POST", "/{index}/_a"},
				{"PUT", "/{index}/_b"},
			},
			methods: []string{http.MethodPost, http.MethodPut},
			wantErr: true,
		},
		{
			name:        "NDJSON keeps spec order",
			variants:    []variant{{"POST", "/_bulk"}, {"PUT", "/_bulk"}},
			methods:     []string{http.MethodPost, http.MethodPut},
			isNDJSON:    true,
			wantMethods: []string{http.MethodPost, http.MethodPut},
		},
		{
			name:        "GET alternative keeps spec order",
			variants:    []variant{{"GET", "/_x"}, {"POST", "/_x"}, {"PUT", "/_x"}},
			methods:     []string{http.MethodGet, http.MethodPost, http.MethodPut},
			wantMethods: []string{http.MethodGet, http.MethodPost, http.MethodPut},
		},
		{
			name:        "POST only",
			variants:    []variant{{"POST", "/_x"}},
			methods:     []string{http.MethodPost},
			wantMethods: []string{http.MethodPost},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ops := make([]struct {
				method string
				op     *openapi3.Operation
				path   *openapi3.PathItem
				url    string
			}, 0, len(tt.variants))
			for _, v := range tt.variants {
				ops = append(ops, struct {
					method string
					op     *openapi3.Operation
					path   *openapi3.PathItem
					url    string
				}{v.method, &openapi3.Operation{Parameters: pathParams(v.url)}, &openapi3.PathItem{}, v.url})
			}

			methods, conds, err := resolvePut("test.op", ops, tt.methods, tt.isNDJSON)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantMethods, methods)
			require.Equal(t, tt.wantConds, conds)
		})
	}
}
