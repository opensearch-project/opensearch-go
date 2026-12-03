// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

func TestWalkerPrimitiveTypes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		schema *openapi3.Schema
		want   string
	}{
		{name: "string", schema: openapi3.NewStringSchema(), want: "string"},
		{name: "boolean", schema: openapi3.NewBoolSchema(), want: "bool"},
		{name: "integer", schema: openapi3.NewIntegerSchema(), want: "int"},
		{name: "int64", schema: openapi3.NewInt64Schema(), want: "int64"},
		{name: "float64", schema: openapi3.NewFloat64Schema(), want: "float64"},
		{name: "float32", schema: &openapi3.Schema{Type: &openapi3.Types{"number"}, Format: "float"}, want: "float32"},

		// OpenAPI 3.1 nullable scalars: type: ["null", <primitive>]. Type.Is
		// matches only single-element sets, so without nullablePrimitiveGoType
		// these would fall through to json.RawMessage (the CAT-record bug).
		// The Go type is the bare primitive; the caller adds the pointer via
		// isNullableSchema.
		{name: "nullable string", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "string"}}, want: "string"},
		{name: "nullable string (null last)", schema: &openapi3.Schema{Type: &openapi3.Types{"string", "null"}}, want: "string"},
		{name: "nullable integer", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "integer"}}, want: "int"},
		{name: "nullable int64", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "integer"}, Format: "int64"}, want: "int64"},
		{name: "nullable number", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "number"}}, want: "float64"},
		{name: "nullable boolean", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "boolean"}}, want: "bool"},
		// Not a nullable-primitive: a genuine multi-type union stays raw.
		{name: "number-or-string union stays raw", schema: &openapi3.Schema{Type: &openapi3.Types{"number", "string"}}, want: "json.RawMessage"},
		// Nullable non-primitives are NOT resolved by nullablePrimitiveGoType:
		// [null, object] / [null, array] have no single Go primitive, so they
		// fall through to json.RawMessage rather than being mis-typed.
		{name: "nullable object stays raw", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "object"}}, want: "json.RawMessage"},
		{name: "nullable array stays raw", schema: &openapi3.Schema{Type: &openapi3.Types{"null", "array"}}, want: "json.RawMessage"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}
			ref := &openapi3.SchemaRef{Value: tt.schema}
			got := w.walkSchema(ref, ir.RootKey("test___Field"), "test", false)
			require.Equal(t, tt.want, got)
		})
	}
}

// TestWalkerStringEnum covers the x-enum-name opt-in: a string schema carrying
// the marker plus an enum: constraint resolves to a registered int-backed iota
// enum type; without the marker (or without values) it stays a plain string.
func TestWalkerStringEnum(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		enum      []any  // schema enum: values
		marker    string // x-enum-name extension value ("" = absent)
		want      string // expected Go type returned by the walker
		wantEnum  bool   // expect an enum type registered under _common___<marker>
		wantPanic bool   // expect the walk to panic (invalid marker identifier)
	}{
		{
			name:     "marker plus values registers enum type",
			enum:     []any{"OK", "NOT_FOUND"},
			marker:   "RestStatus",
			want:     "RestStatus",
			wantEnum: true,
		},
		{
			name:   "no marker stays string",
			enum:   []any{"OK", "NOT_FOUND"}, // values but no x-enum-name marker
			marker: "",
			want:   "string",
		},
		{
			name:   "marker but no values stays string",
			enum:   nil, // marker present but empty enum
			marker: "RestStatus",
			want:   "string",
		},
		// An x-enum-name that is not a valid Go identifier is a spec defect that
		// would emit uncompilable Go; the walker panics rather than proceed.
		{name: "marker with space panics", enum: []any{"OK"}, marker: "rest status", wantPanic: true},
		{name: "marker leading digit panics", enum: []any{"OK"}, marker: "123Status", wantPanic: true},
		{name: "marker with hyphen panics", enum: []any{"OK"}, marker: "rest-status", wantPanic: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			schema := openapi3.NewStringSchema()
			schema.Enum = tt.enum
			if tt.marker != "" {
				schema.Extensions = map[string]any{extEnumName: tt.marker}
			}

			walk := func() string {
				return w.walkSchema(&openapi3.SchemaRef{Value: schema}, ir.RootKey("security._common___Ok"), "security", true)
			}
			if tt.wantPanic {
				require.Panics(t, func() { _ = walk() })
				return
			}

			got := walk()
			require.Equal(t, tt.want, got)

			reg2, ok := reg.lookup(ir.RootKey("_common___" + tt.marker))
			if !tt.wantEnum {
				require.False(t, ok, "no enum type should be registered")
				return
			}
			require.True(t, ok, "enum type should be registered under its _common key")
			require.True(t, reg2.IsEnum)
			require.True(t, reg2.IsShared)
			require.Equal(t, []string{"OK", "NOT_FOUND"}, reg2.EnumValues)
		})
	}
}

// TestWalkerStringEnumShared covers a marker referenced by more than one field:
// identical value sets register once and are reused; conflicting value sets are
// a spec defect and panic rather than letting the second field silently inherit
// the first enum's values.
func TestWalkerStringEnumShared(t *testing.T) {
	t.Parallel()

	type walk struct {
		key    string // schema key for this walk
		values []any  // enum: values for the marker "RestStatus"
	}
	tests := []struct {
		name      string
		walks     []walk
		want      string // expected Go type from every non-panicking walk
		wantPanic bool   // expect the final walk to panic
	}{
		{
			name: "same values shared across fields registers once",
			walks: []walk{
				{key: "security._common___Ok", values: []any{"OK"}},
				{key: "security._common___Created", values: []any{"OK"}},
			},
			want: "RestStatus",
		},
		{
			name: "conflicting values panics",
			walks: []walk{
				{key: "security._common___Ok", values: []any{"OK", "NOT_FOUND"}},
				{key: "security._common___Created", values: []any{"OK", "CREATED"}},
			},
			want:      "RestStatus",
			wantPanic: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			schemaFor := func(values []any) *openapi3.SchemaRef {
				s := openapi3.NewStringSchema()
				s.Enum = values
				s.Extensions = map[string]any{extEnumName: "RestStatus"}
				return &openapi3.SchemaRef{Value: s}
			}

			for i, wk := range tt.walks {
				last := i == len(tt.walks)-1
				do := func() string { return w.walkSchema(schemaFor(wk.values), ir.RootKey(wk.key), "security", true) }
				if last && tt.wantPanic {
					require.Panics(t, func() { _ = do() })
					return
				}
				require.Equal(t, tt.want, do())
			}
		})
	}
}

// TestWalkerStringEnumViaRef covers the x-enum-name opt-in arriving through a
// component $ref rather than an inline string. A $ref'd string schema bypasses
// resolveInlineSchema's inline-string branch and reaches resolvePropertylessSchema,
// which must consult the marker before the plain-primitive fallback; otherwise
// the enum marker is silently lost and the field emits a plain string.
func TestWalkerStringEnumViaRef(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	enumSchema := openapi3.NewStringSchema()
	enumSchema.Enum = []any{"OK", "NOT_FOUND"}
	enumSchema.Extensions = map[string]any{extEnumName: "RestStatus"}

	ref := &openapi3.SchemaRef{
		Ref:   "#/components/schemas/_common___RestStatus",
		Value: enumSchema,
	}
	got := w.walkSchema(ref, ir.RootKey("security___Status"), "security", false)
	require.Equal(t, "RestStatus", got)

	registered, ok := reg.lookup(ir.RootKey("_common___RestStatus"))
	require.True(t, ok, "enum type should be registered even when reached via $ref")
	require.True(t, registered.IsEnum)
	require.Equal(t, []string{"OK", "NOT_FOUND"}, registered.EnumValues)
}

func TestWalkerOpaqueString(t *testing.T) {
	t.Parallel()

	named := func() *openapi3.Schema {
		s := openapi3.NewStringSchema()
		s.Description = "Identifies a point in time."
		s.Extensions = map[string]any{extTypeName: "PITID"}
		return s
	}
	const key = "#/components/schemas/_common___PitId"
	tests := []struct {
		name   string
		schema *openapi3.SchemaRef
		want   string
	}{
		{name: "an inline string schema", schema: &openapi3.SchemaRef{Value: named()}, want: "PITID"},
		{name: "a component reached via $ref", schema: &openapi3.SchemaRef{Ref: key, Value: named()}, want: "PITID"},
		{
			name: "array items reached via $ref",
			schema: &openapi3.SchemaRef{Value: &openapi3.Schema{
				Type:  &openapi3.Types{openapi3.TypeArray},
				Items: &openapi3.SchemaRef{Ref: key, Value: named()},
			}},
			want: "[]PITID",
		},
		{name: "a string without the marker stays a string", schema: &openapi3.SchemaRef{Value: openapi3.NewStringSchema()}, want: "string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			require.Equal(t, tt.want, w.walkSchema(tt.schema, ir.RootKey("test___Field"), "test", false))
			registered, ok := reg.lookup(ir.RootKey("_common___PITID"))
			if tt.want == "string" {
				require.False(t, ok)
				return
			}
			require.True(t, ok, "the opaque type is registered once, shared")
			require.True(t, registered.IsOpaqueString)
			require.False(t, registered.IsStringEnum)
			require.Equal(t, "Identifies a point in time.", registered.Comment)
		})
	}
}

func TestWalkerArrayType(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := openapi3.NewArraySchema()
	schema.Items = &openapi3.SchemaRef{Value: openapi3.NewStringSchema()}

	ref := &openapi3.SchemaRef{Value: schema}
	got := w.walkSchema(ref, ir.RootKey("test___List"), "test", false)
	require.Equal(t, "[]string", got)
}

func TestWalkerMapType(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := openapi3.NewObjectSchema()
	schema.AdditionalProperties = openapi3.AdditionalProperties{
		Schema: &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
	}

	ref := &openapi3.SchemaRef{Value: schema}
	got := w.walkSchema(ref, ir.RootKey("test___Map"), "test", false)
	require.Equal(t, "map[string]string", got)
}

func TestWalkerObjectWithProperties(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := openapi3.NewObjectSchema()
	schema.Properties = openapi3.Schemas{
		"cluster_name": &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		"status":       &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		"timed_out":    &openapi3.SchemaRef{Value: openapi3.NewBoolSchema()},
		"node_count":   &openapi3.SchemaRef{Value: openapi3.NewIntegerSchema()},
	}
	schema.Required = []string{"cluster_name", "status"}

	ref := &openapi3.SchemaRef{Value: schema}
	got := w.walkSchema(ref, ir.RootKey("cluster.health___HealthResponseBody"), "cluster.health", true)
	require.Equal(t, "ClusterHealthResp", got)

	registered, ok := reg.lookupByName("ClusterHealthResp")
	require.True(t, ok)
	require.True(t, registered.IsResp)
	require.Len(t, registered.Fields, 4)

	fieldMap := make(map[string]goField)
	for _, f := range registered.Fields {
		fieldMap[f.JSONName] = f
	}

	// Required fields: not pointers.
	require.Equal(t, "string", fieldMap["cluster_name"].GoType)
	require.False(t, fieldMap["cluster_name"].IsPointer)
	require.Equal(t, "string", fieldMap["status"].GoType)
	require.False(t, fieldMap["status"].IsPointer)

	// Optional fields: pointers.
	require.Equal(t, "*bool", fieldMap["timed_out"].GoType)
	require.True(t, fieldMap["timed_out"].IsPointer)
	require.Equal(t, "*int", fieldMap["node_count"].GoType)
	require.True(t, fieldMap["node_count"].IsPointer)
}

func TestWalkerScalarAliasInlined(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	ref := &openapi3.SchemaRef{
		Ref:   "#/components/schemas/_common___Name",
		Value: openapi3.NewStringSchema(),
	}
	got := w.walkSchema(ref, ir.RootKey("_common___Name"), "test", false)
	require.Equal(t, "string", got)

	// Should NOT be registered as a named type.
	_, ok := reg.lookupByName("Name")
	require.False(t, ok)
}

func TestWalkerNamedRef(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := openapi3.NewObjectSchema()
	schema.Properties = openapi3.Schemas{
		"total":      &openapi3.SchemaRef{Value: openapi3.NewIntegerSchema()},
		"successful": &openapi3.SchemaRef{Value: openapi3.NewIntegerSchema()},
		"failed":     &openapi3.SchemaRef{Value: openapi3.NewIntegerSchema()},
	}
	schema.Required = []string{"total", "successful", "failed"}

	ref := &openapi3.SchemaRef{
		Ref:   "#/components/schemas/_common___ShardStatistics",
		Value: schema,
	}
	got := w.walkSchema(ref, ir.RootKey("_common___ShardStatistics"), "test", false)
	require.Equal(t, "ShardStatistics", got)

	registered, ok := reg.lookupByName("ShardStatistics")
	require.True(t, ok)
	require.True(t, registered.IsShared)
	require.Len(t, registered.Fields, 3)
}

func TestWalkerDedup(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := openapi3.NewObjectSchema()
	schema.Properties = openapi3.Schemas{
		"total": &openapi3.SchemaRef{Value: openapi3.NewIntegerSchema()},
	}
	schema.Required = []string{"total"}

	// Walk the same ref twice.
	ref := &openapi3.SchemaRef{
		Ref:   "#/components/schemas/_common___ShardStatistics",
		Value: schema,
	}
	got1 := w.walkSchema(ref, ir.RootKey("_common___ShardStatistics"), "test", false)
	got2 := w.walkSchema(ref, ir.RootKey("_common___ShardStatistics"), "test", false)
	require.Equal(t, "ShardStatistics", got1)
	require.Equal(t, "ShardStatistics", got2)
	require.Len(t, reg.all(), 1)
}

func TestWalkerAllOf(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	base := openapi3.NewObjectSchema()
	base.Properties = openapi3.Schemas{
		"acknowledged": &openapi3.SchemaRef{Value: openapi3.NewBoolSchema()},
	}
	base.Required = []string{"acknowledged"}

	extra := openapi3.NewObjectSchema()
	extra.Properties = openapi3.Schemas{
		"shards_acknowledged": &openapi3.SchemaRef{Value: openapi3.NewBoolSchema()},
	}

	combined := &openapi3.Schema{
		AllOf: openapi3.SchemaRefs{
			{Value: base},
			{Value: extra},
		},
	}

	ref := &openapi3.SchemaRef{Value: combined}
	got := w.walkSchema(ref, ir.RootKey("indices.create___CreateResponseBody"), "indices.create", true)
	require.Equal(t, "IndicesCreateResp", got)

	registered, ok := reg.lookupByName("IndicesCreateResp")
	require.True(t, ok)
	require.Len(t, registered.Fields, 2)

	fieldMap := make(map[string]goField)
	for _, f := range registered.Fields {
		fieldMap[f.JSONName] = f
	}
	require.Equal(t, "bool", fieldMap["acknowledged"].GoType)
	require.Equal(t, "*bool", fieldMap["shards_acknowledged"].GoType)
}

// TestWalkerAllOfOneOfMember pins the fields an allOf gets from an inline member
// that is a oneOf of object branches, the shape of AggregationContainer:
//
//	allOf:
//	  - $ref: Aggregation
//	  - oneOf:
//	      - $ref: AdjacencyMatrixAggregation  # allOf [$ref BucketAggregationBase, {adjacency_matrix}]
//	      - {properties: {avg, aggs}, required: [avg]}
//	      - {oneOf: [{properties: {max}}]}    # a union nested in a branch
//
// The oneOf member has no properties of its own, so its fields come from the
// branches. Each branch's properties, followed through its allOf chain and any
// nested union, become optional fields: exactly one branch is present on the
// wire, so none can be required. A name two branches declare is merged once. An
// anyOf member merges the same way.
func TestWalkerAllOfOneOfMember(t *testing.T) {
	t.Parallel()

	const (
		aggKey     = "_common.aggregations___Aggregation"
		bucketKey  = "_common.aggregations___BucketAggregationBase"
		adjKey     = "_common.aggregations___AdjacencyMatrixAggregation"
		contKey    = "_common.aggregations___AggregationContainer"
		schemasRef = "#/components/schemas/"
	)

	newSpec := func() (*openapi3.T, *openapi3.Schema) {
		agg := openapi3.NewObjectSchema()
		agg.Properties = openapi3.Schemas{"meta": {Value: openapi3.NewStringSchema()}}

		bucket := openapi3.NewObjectSchema()
		bucket.Properties = openapi3.Schemas{"aggs": {Value: openapi3.NewStringSchema()}}

		adjFields := openapi3.NewObjectSchema()
		adjFields.Properties = openapi3.Schemas{"adjacency_matrix": {Value: openapi3.NewIntegerSchema()}}
		adjFields.Required = []string{"adjacency_matrix"}
		adj := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
			{Ref: schemasRef + bucketKey, Value: bucket},
			{Value: adjFields},
		}}

		avg := openapi3.NewObjectSchema()
		avg.Properties = openapi3.Schemas{
			"avg":  {Value: openapi3.NewIntegerSchema()},
			"aggs": {Value: openapi3.NewStringSchema()}, // also declared by BucketAggregationBase
		}
		avg.Required = []string{"avg"}

		maxBranch := openapi3.NewObjectSchema()
		maxBranch.Properties = openapi3.Schemas{"max": {Value: openapi3.NewIntegerSchema()}}
		nested := &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Value: maxBranch}}}

		union := openapi3.NewObjectSchema()
		union.OneOf = openapi3.SchemaRefs{
			{Ref: schemasRef + adjKey, Value: adj},
			{Value: avg},
			{Value: nested},
		}

		spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
			aggKey:    {Value: agg},
			bucketKey: {Value: bucket},
			adjKey:    {Value: adj},
		}}}
		return spec, union
	}

	tests := []struct {
		name string
		// build returns the schema to walk and the key to walk it under.
		build func(spec *openapi3.T, union *openapi3.Schema) (*openapi3.SchemaRef, ir.SchemaKey)
		want  string
	}{
		{
			name: "named schema",
			build: func(spec *openapi3.T, union *openapi3.Schema) (*openapi3.SchemaRef, ir.SchemaKey) {
				container := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
					{Ref: schemasRef + aggKey, Value: spec.Components.Schemas[aggKey].Value},
					{Value: union},
				}}
				spec.Components.Schemas[contKey] = &openapi3.SchemaRef{Value: container}
				return &openapi3.SchemaRef{Ref: schemasRef + contKey, Value: container}, ir.RootKey(contKey)
			},
			want: "CommonAggregationsAggregationContainer",
		},
		{
			name: "anyOf member",
			build: func(spec *openapi3.T, union *openapi3.Schema) (*openapi3.SchemaRef, ir.SchemaKey) {
				union.AnyOf, union.OneOf = union.OneOf, nil
				container := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
					{Ref: schemasRef + aggKey, Value: spec.Components.Schemas[aggKey].Value},
					{Value: union},
				}}
				spec.Components.Schemas[contKey] = &openapi3.SchemaRef{Value: container}
				return &openapi3.SchemaRef{Ref: schemasRef + contKey, Value: container}, ir.RootKey(contKey)
			},
			want: "CommonAggregationsAggregationContainer",
		},
		{
			// An inline property member keeps this a struct merge rather than a
			// narrowed union (see narrowedUnionMember), so it reaches resolveAllOf.
			name: "inline schema",
			build: func(spec *openapi3.T, union *openapi3.Schema) (*openapi3.SchemaRef, ir.SchemaKey) {
				extra := openapi3.NewObjectSchema()
				extra.Properties = openapi3.Schemas{"name": {Value: openapi3.NewStringSchema()}}
				return &openapi3.SchemaRef{Value: &openapi3.Schema{AllOf: openapi3.SchemaRefs{
					{Ref: schemasRef + aggKey, Value: spec.Components.Schemas[aggKey].Value},
					{Value: extra},
					{Value: union},
				}}}, ir.RootKey("search___Body").Property("aggs")
			},
			want: "SearchBodyAggs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec, union := newSpec()
			ref, key := tt.build(spec, union)

			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: spec, inFlight: make(set[ir.SchemaKey])}
			got := w.walkSchema(ref, key, "search", false)
			require.Equal(t, tt.want, got)

			registered, ok := reg.lookupByName(got)
			require.True(t, ok)
			byJSON := make(map[string]goField)
			declared := make(map[string]int)
			var embeds []string
			for _, f := range registered.Fields {
				if f.IsEmbed {
					embeds = append(embeds, f.GoType)
					continue
				}
				byJSON[f.JSONName] = f
				declared[f.JSONName]++
			}
			require.Equal(t, []string{"CommonAggregationsAggregation"}, embeds)
			require.Equal(t, 1, declared["aggs"], "two branches declare aggs; the struct holds it once")
			for name, goType := range map[string]string{
				"adjacency_matrix": "*int",
				"aggs":             "*string",
				"avg":              "*int",
				"max":              "*int",
			} {
				f, ok := byJSON[name]
				require.True(t, ok, "branch property %q missing from the merged struct", name)
				require.True(t, f.OmitEmpty, "%q comes from one oneOf branch and must be optional", name)
				require.Equal(t, goType, f.GoType, "%q", name)
			}
		})
	}
}

// TestWalkerAllOfNarrowedUnionNamed pins that a named allOf narrowing a union base
// with a union whose branches declare no properties resolves to that union, the
// shape of BucketsQueryContainer:
//
//	allOf:
//	  - $ref: Buckets        # oneOf [keyed map, array] over the erased TBucket
//	  - oneOf:
//	      - {type: object, additionalProperties: {$ref: QueryContainer}}
//	      - {type: array, items: {$ref: QueryContainer}}
//
// A struct merge takes no field from the narrowing member and would keep only the
// erased base, losing the QueryContainer element type.
func TestWalkerAllOfNarrowedUnionNamed(t *testing.T) {
	t.Parallel()

	const (
		bucketsKey = "_common.aggregations___Buckets"
		queryKey   = "_common.query_dsl___QueryContainer"
		contKey    = "_common.aggregations___BucketsQueryContainer"
		schemasRef = "#/components/schemas/"
	)

	query := openapi3.NewObjectSchema()
	query.Properties = openapi3.Schemas{"term": {Value: openapi3.NewStringSchema()}}

	erased := openapi3.NewObjectSchema()
	buckets := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		{Value: openapi3.NewObjectSchema().WithAdditionalProperties(erased)},
		{Value: openapi3.NewArraySchema().WithItems(erased)},
	}}

	queryRef := &openapi3.SchemaRef{Ref: schemasRef + queryKey, Value: query}
	keyed := openapi3.NewObjectSchema()
	keyed.AdditionalProperties = openapi3.AdditionalProperties{Schema: queryRef}
	listed := openapi3.NewArraySchema()
	listed.Items = queryRef

	container := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		{Ref: schemasRef + bucketsKey, Value: buckets},
		{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Value: keyed}, {Value: listed}}}},
	}}

	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		bucketsKey: {Value: buckets},
		queryKey:   {Value: query},
		contKey:    {Value: container},
	}}}

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: spec, inFlight: make(set[ir.SchemaKey])}
	got := w.walkSchema(&openapi3.SchemaRef{Ref: schemasRef + contKey, Value: container}, ir.RootKey(contKey), "search", false)
	require.Equal(t, "CommonAggregationsBucketsQueryContainer", got)

	registered, ok := reg.lookupByName(got)
	require.True(t, ok)
	require.True(t, registered.IsUnion, "a struct merge would keep only the erased Buckets base")
	branchTypes := make([]string, 0, len(registered.Branches))
	for _, b := range registered.Branches {
		branchTypes = append(branchTypes, b.GoType)
	}
	require.Contains(t, branchTypes, "[]CommonQueryDSLQueryContainer")
}

// TestWalkerAllOfMergeTypeConflict pins that generation fails when two oneOf
// branches merged into one struct declare the same JSON name with different Go
// types: the struct holds one field per name, so keeping either would silently
// drop the other's shape.
func TestWalkerAllOfMergeTypeConflict(t *testing.T) {
	t.Parallel()

	const (
		aggKey     = "_common.aggregations___Aggregation"
		contKey    = "_common.aggregations___AggregationContainer"
		schemasRef = "#/components/schemas/"
	)

	agg := openapi3.NewObjectSchema()
	agg.Properties = openapi3.Schemas{"meta": {Value: openapi3.NewStringSchema()}}

	asInt := openapi3.NewObjectSchema()
	asInt.Properties = openapi3.Schemas{"value": {Value: openapi3.NewIntegerSchema()}}
	asString := openapi3.NewObjectSchema()
	asString.Properties = openapi3.Schemas{"value": {Value: openapi3.NewStringSchema()}}

	container := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		{Ref: schemasRef + aggKey, Value: agg},
		{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Value: asInt}, {Value: asString}}}},
	}}
	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		aggKey:  {Value: agg},
		contKey: {Value: container},
	}}}

	w := &walker{registry: newTypeRegistry(opensearchAPIPkgName), spec: spec, inFlight: make(set[ir.SchemaKey])}
	require.PanicsWithValue(t,
		`appendMergedField: _common.aggregations___AggregationContainer: allOf members declare "value" as both "*int" and "*string"`,
		func() {
			w.walkSchema(&openapi3.SchemaRef{Ref: schemasRef + contKey, Value: container}, ir.RootKey(contKey), "search", false)
		})
}

// TestWalkerAllOfOneOfMemberRecursiveBranch pins that merging a oneOf branch
// whose allOf chain refers back to itself terminates and still collects every
// property along the chain:
//
//	allOf:
//	  - $ref: Aggregation
//	  - oneOf:
//	      - $ref: A          # allOf [$ref B, {a}]
//	                         # B: allOf [$ref A, {b}]
//
// Both the narrowed-union check and the field merge walk the branch, so a
// missing cycle guard on either overflows the stack.
func TestWalkerAllOfOneOfMemberRecursiveBranch(t *testing.T) {
	t.Parallel()

	const (
		aggKey     = "_common.aggregations___Aggregation"
		aKey       = "_common.aggregations___A"
		bKey       = "_common.aggregations___B"
		contKey    = "_common.aggregations___AggregationContainer"
		schemasRef = "#/components/schemas/"
	)

	agg := openapi3.NewObjectSchema()
	agg.Properties = openapi3.Schemas{"meta": {Value: openapi3.NewStringSchema()}}

	aProps := openapi3.NewObjectSchema()
	aProps.Properties = openapi3.Schemas{"a": {Value: openapi3.NewIntegerSchema()}}
	bProps := openapi3.NewObjectSchema()
	bProps.Properties = openapi3.Schemas{"b": {Value: openapi3.NewStringSchema()}}

	a := &openapi3.Schema{}
	b := &openapi3.Schema{}
	a.AllOf = openapi3.SchemaRefs{{Ref: schemasRef + bKey, Value: b}, {Value: aProps}}
	b.AllOf = openapi3.SchemaRefs{{Ref: schemasRef + aKey, Value: a}, {Value: bProps}}

	container := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		{Ref: schemasRef + aggKey, Value: agg},
		{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Ref: schemasRef + aKey, Value: a}}}},
	}}
	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		aggKey:  {Value: agg},
		aKey:    {Value: a},
		bKey:    {Value: b},
		contKey: {Value: container},
	}}}

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: spec, inFlight: make(set[ir.SchemaKey])}
	got := w.walkSchema(&openapi3.SchemaRef{Ref: schemasRef + contKey, Value: container}, ir.RootKey(contKey), "search", false)
	require.Equal(t, "CommonAggregationsAggregationContainer", got)

	registered, ok := reg.lookupByName(got)
	require.True(t, ok)
	types := make(map[string]string)
	for _, f := range registered.Fields {
		if !f.IsEmbed {
			types[f.JSONName] = f.GoType
		}
	}
	require.Equal(t, map[string]string{"a": "*int", "b": "*string"}, types)
}

// TestWalkerAllOfOneOfMemberRefBranchTypes pins that an inline type nested in a
// $ref branch resolves to the type the referenced schema gets when walked
// directly, so merging the branch into the container emits no second copy of it
// under the container's name.
func TestWalkerAllOfOneOfMemberRefBranchTypes(t *testing.T) {
	t.Parallel()

	const (
		aggKey     = "_common.aggregations___Aggregation"
		rangeKey   = "_common.aggregations___RangeAggregation"
		contKey    = "_common.aggregations___AggregationContainer"
		schemasRef = "#/components/schemas/"
	)

	agg := openapi3.NewObjectSchema()
	agg.Properties = openapi3.Schemas{"meta": {Value: openapi3.NewStringSchema()}}

	bounds := openapi3.NewObjectSchema()
	bounds.Properties = openapi3.Schemas{
		"from": {Value: openapi3.NewIntegerSchema()},
		"to":   {Value: openapi3.NewIntegerSchema()},
	}
	rangeAgg := openapi3.NewObjectSchema()
	rangeAgg.Properties = openapi3.Schemas{"bounds": {Value: bounds}}

	container := &openapi3.Schema{AllOf: openapi3.SchemaRefs{
		{Ref: schemasRef + aggKey, Value: agg},
		{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{{Ref: schemasRef + rangeKey, Value: rangeAgg}}}},
	}}
	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		aggKey:   {Value: agg},
		rangeKey: {Value: rangeAgg},
		contKey:  {Value: container},
	}}}

	fieldType := func(w *walker, typeName, jsonName string) string {
		t.Helper()
		registered, ok := w.registry.lookupByName(typeName)
		require.True(t, ok, "%q not registered", typeName)
		for _, f := range registered.Fields {
			if f.JSONName == jsonName {
				return strings.TrimPrefix(f.GoType, "*")
			}
		}
		require.Failf(t, "field missing", "%q has no %q field", typeName, jsonName)
		return ""
	}

	w := &walker{registry: newTypeRegistry(opensearchAPIPkgName), spec: spec, inFlight: make(set[ir.SchemaKey])}
	direct := w.walkSchema(&openapi3.SchemaRef{Ref: schemasRef + rangeKey, Value: rangeAgg}, ir.RootKey(rangeKey), "search", false)
	merged := w.walkSchema(&openapi3.SchemaRef{Ref: schemasRef + contKey, Value: container}, ir.RootKey(contKey), "search", false)

	want := fieldType(w, direct, "bounds")
	require.Equal(t, want, fieldType(w, merged, "bounds"))
	_, dup := w.registry.lookupByName("CommonAggregationsAggregationContainerBounds")
	require.False(t, dup, "the nested type must not be re-emitted under the container's name")
}

// TestAppendMergedField pins how allOf merging handles a JSON name it has already
// seen: the first declaration is kept, a later one of the same type (pointer
// aside) is dropped, and a later one of a different type panics.
func TestAppendMergedField(t *testing.T) {
	t.Parallel()

	first := goField{JSONName: "aggs", GoType: "*string"}
	tests := []struct {
		name      string
		next      goField
		want      []goField
		wantPanic string
	}{
		{
			name: "new name appended",
			next: goField{JSONName: "avg", GoType: "*int"},
			want: []goField{first, {JSONName: "avg", GoType: "*int"}},
		},
		{
			name: "same name and type dropped",
			next: goField{JSONName: "aggs", GoType: "*string"},
			want: []goField{first},
		},
		{
			name: "same name, pointer aside, dropped",
			next: goField{JSONName: "aggs", GoType: "string"},
			want: []goField{first},
		},
		{
			name:      "same name, different type panics",
			next:      goField{JSONName: "aggs", GoType: "*int"},
			wantPanic: `appendMergedField: k: allOf members declare "aggs" as both "*string" and "*int"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seen := make(map[string]string)
			fields := appendMergedField(nil, seen, first, ir.RootKey("k"))
			if tt.wantPanic != "" {
				require.PanicsWithValue(t, tt.wantPanic, func() { appendMergedField(fields, seen, tt.next, ir.RootKey("k")) })
				return
			}
			require.Equal(t, tt.want, appendMergedField(fields, seen, tt.next, ir.RootKey("k")))
		})
	}
}

func TestWalkerOneOfUnion(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := &openapi3.Schema{
		OneOf: openapi3.SchemaRefs{
			{Value: openapi3.NewStringSchema()},
			{Value: openapi3.NewIntegerSchema()},
		},
	}

	ref := &openapi3.SchemaRef{Value: schema}
	got := w.walkSchema(ref, ir.RootKey("test___Union"), "test", false)
	require.Equal(t, "TestUnion", got)

	registered, ok := reg.lookup(ir.RootKey("test___Union"))
	require.True(t, ok)
	require.True(t, registered.IsUnion)
	require.Len(t, registered.Branches, 2)
	require.Equal(t, "String", registered.Branches[0].Name)
	require.Equal(t, "Int", registered.Branches[1].Name)
}

// TestWalkerRefUnionNameCollision pins the key a $ref'd oneOf union registers
// under, across the three cases resolveRefUnion distinguishes.
//
// The default is the REFERENCED schema's own key: a $ref'd schema is a named
// schema with its own identity, and keying it by the caller's field path both
// mangled the name (_common.analysis___Analyzer emitted as
// IndicesIndexSettingsAnalysisAnalyzerValue) and discarded the identity carrying
// the schema's discriminator.
//
// The parent-scoped key is the fallback for a name clash, and it in turn falls
// back to the referenced key when it would collide with the PARENT struct's own
// name -- the tasks.list bug, where the union registers first and the parent is
// then silently dropped, degrading the whole parent response to json.RawMessage.
// The parent-name check compares BOTH the non-resp (schemaTypeName(_, false)) and
// resp-body (schemaTypeName(_, true)) forms, because for non-_common keys those
// differ; the cases below exercise each operand.
func TestWalkerRefUnionNameCollision(t *testing.T) {
	t.Parallel()

	const (
		infosKey = "tasks._common___TaskInfos"
		group    = "tasks._common"
	)

	tests := []struct {
		name string
		// parentKey is the response schema key.
		parentKey string
		// field is the parent property name holding the $ref to the oneOf.
		field string
		// preRegisterName, when non-empty, is a Go type name to occupy before the
		// walk, forcing the referenced schema's own key to be unavailable.
		preRegisterName string
		// matchForm records which parent-name form the parent-scoped union name
		// collides with: "false" (non-resp), "true" (resp-body), or "none".
		matchForm string
		// wantParentName is the parent struct's resolved Go name.
		wantParentName string
		// wantUnionKey is the registry key the union must register under.
		wantUnionKey ir.SchemaKey
		// wantFieldType is the parent field's Go type expression.
		wantFieldType string
	}{
		{
			// The default: the referenced schema keeps its own identity, so the
			// union is named for the schema rather than for the field that
			// referenced it. The parent-scoped name would not have collided here,
			// which is exactly the case that used to take it.
			name:           "ref key is the default",
			parentKey:      "tasks._common___TaskListResponseBase",
			field:          "result",
			matchForm:      "none",
			wantParentName: "TasksTaskListRespBase",
			wantUnionKey:   ir.RootKey(infosKey),
			wantFieldType:  "*TasksTaskInfos",
		},
		{
			// The referenced schema's name is taken by an unrelated schema, so
			// registering under it would be dropped by the registry and the union
			// would degrade to json.RawMessage. Fall back to the parent-scoped key,
			// which here does not collide with the parent's own name.
			name:            "taken ref name falls back to parent-scoped key",
			parentKey:       "tasks._common___TaskListResponseBase",
			field:           "result",
			preRegisterName: "TasksTaskInfos",
			matchForm:       "none",
			wantParentName:  "TasksTaskListRespBase",
			wantUnionKey:    ir.RootKey("tasks._common___TaskListResponseBase").Property("result"),
			wantFieldType:   "*TasksTaskListRespBaseResult",
		},
		{
			// Ref name taken AND the parent-scoped name equals the parent struct's
			// own name in its non-resp form (a _common parent, where both forms are
			// equal): the FIRST operand of the parent-name check. Taking the
			// parent-scoped key would drop the parent, so the referenced key is used
			// despite being taken: the union is lost rather than the parent, and the
			// field falls back to raw JSON rather than taking the squatter's type.
			name:            "taken ref name plus non-resp parent collision keeps ref key",
			parentKey:       "tasks._common___TaskListResponseBase",
			field:           "tasks",
			preRegisterName: "TasksTaskInfos",
			matchForm:       "false",
			wantParentName:  "TasksTaskListRespBase",
			wantUnionKey:    ir.RootKey(infosKey),
			wantFieldType:   goTypeRawMessage,
		},
		{
			// Same, isolating the SECOND operand: a non-_common parent whose two name
			// forms differ (TasksResponse vs TasksResp), where the parent-scoped
			// union name (TasksResp) matches ONLY the resp-body form.
			name:            "taken ref name plus resp-body parent collision keeps ref key",
			parentKey:       "tasks___Response",
			field:           "tasks",
			preRegisterName: "TasksTaskInfos",
			matchForm:       "true",
			wantParentName:  "TasksResp",
			wantUnionKey:    ir.RootKey(infosKey),
			wantFieldType:   goTypeRawMessage,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Verify the precondition so each case is a real regression test
			// rather than a tautology: confirm which name form (if any) the
			// parent-scoped union name actually collides with.
			unionName := schemaTypeName(ir.RootKey(tt.parentKey).Property(tt.field), false)
			matchFalse := unionName == schemaTypeName(ir.RootKey(tt.parentKey), false)
			matchTrue := unionName == schemaTypeName(ir.RootKey(tt.parentKey), true)
			switch tt.matchForm {
			case "false":
				require.True(t, matchFalse, "expected collision on non-resp form")
			case "true":
				require.True(t, matchTrue && !matchFalse, "expected collision on resp-body form only")
			case "none":
				require.False(t, matchFalse || matchTrue, "expected no collision")
			}

			// The referenced oneOf schema (array-of-object | map).
			infos := &openapi3.Schema{
				OneOf: openapi3.SchemaRefs{
					{Value: &openapi3.Schema{
						Type:  &openapi3.Types{"array"},
						Items: &openapi3.SchemaRef{Value: openapi3.NewObjectSchema()},
					}},
					{Value: &openapi3.Schema{
						Type: &openapi3.Types{"object"},
						AdditionalProperties: openapi3.AdditionalProperties{
							Schema: &openapi3.SchemaRef{Value: openapi3.NewObjectSchema()},
						},
					}},
				},
			}
			infosRef := &openapi3.SchemaRef{
				Ref:   "#/components/schemas/" + infosKey,
				Value: infos, // pre-resolved, as the loader would leave it
			}

			parent := openapi3.NewObjectSchema()
			parent.Properties = openapi3.Schemas{tt.field: infosRef}

			spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
				tt.parentKey: &openapi3.SchemaRef{Value: parent},
				infosKey:     infosRef,
			}}}

			reg := newTypeRegistry(opensearchAPIPkgName)
			if tt.preRegisterName != "" {
				_, ok := reg.register(&goType{Name: tt.preRegisterName, SchemaRef: ir.RootKey("unrelated___Squatter")})
				require.True(t, ok, "pre-registration must succeed")
			}
			w := &walker{registry: reg, spec: spec, inFlight: make(set[ir.SchemaKey])}

			parentName := w.walkSchema(spec.Components.Schemas[tt.parentKey], ir.RootKey(tt.parentKey), group, true)

			// The parent struct survives as a typed struct in every case.
			require.Equal(t, tt.wantParentName, parentName)
			parentType, ok := reg.lookup(ir.RootKey(tt.parentKey))
			require.True(t, ok, "parent struct must be registered, not silently dropped")
			require.False(t, parentType.IsUnion)
			require.Len(t, parentType.Fields, 1)

			// The field is typed and the union keyed as expected.
			field := parentType.Fields[0]
			require.Equal(t, tt.field, field.JSONName)
			require.Equal(t, tt.wantFieldType, field.GoType)

			if tt.preRegisterName != "" && tt.matchForm != "none" {
				// The union lost the name race to the squatter, which is the lesser
				// evil: the parent struct survives. The registry records the loss.
				require.NotEmpty(t, reg.collisions, "the dropped union must be reported")
				return
			}
			unionType, ok := reg.lookup(tt.wantUnionKey)
			require.True(t, ok, "union must be registered under %q", tt.wantUnionKey)
			require.True(t, unionType.IsUnion)
			require.Empty(t, reg.collisions)
		})
	}
}

func TestWalkerCollectionNotPointer(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	schema := openapi3.NewObjectSchema()
	schema.Properties = openapi3.Schemas{
		"names": &openapi3.SchemaRef{Value: &openapi3.Schema{
			Type:  &openapi3.Types{"array"},
			Items: &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		}},
		"counts": &openapi3.SchemaRef{Value: &openapi3.Schema{
			Type: &openapi3.Types{"object"},
			AdditionalProperties: openapi3.AdditionalProperties{
				Schema: &openapi3.SchemaRef{Value: openapi3.NewIntegerSchema()},
			},
		}},
	}
	// Not required - but collections shouldn't become pointers.

	ref := &openapi3.SchemaRef{Value: schema}
	w.walkSchema(ref, ir.RootKey("test___Container"), "test", false)

	registered, ok := reg.lookupByName("TestContainer")
	require.True(t, ok)

	fieldMap := make(map[string]goField)
	for _, f := range registered.Fields {
		fieldMap[f.JSONName] = f
	}
	require.Equal(t, "[]string", fieldMap["names"].GoType)
	require.False(t, fieldMap["names"].IsPointer)
	require.Equal(t, "map[string]int", fieldMap["counts"].GoType)
	require.False(t, fieldMap["counts"].IsPointer)
}

// A json.RawMessage field must never be a pointer - nil already encodes absent
// - but its omitempty must still follow the spec. Forcing omitempty off makes an
// unset field marshal to an explicit `null`, and OpenSearch's ObjectParser
// declares object-typed fields ValueType.OBJECT (START_OBJECT only), so that
// null is a 400 rather than an omission. See the `upsert` field of _update.
func TestWalkerRawMessageOmitEmpty(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		schema        *openapi3.Schema
		required      bool
		wantOmitEmpty bool
	}{
		{
			name:          "non-required object omits",
			schema:        openapi3.NewObjectSchema(),
			wantOmitEmpty: true,
		},
		{
			name:          "required object always emitted",
			schema:        openapi3.NewObjectSchema(),
			required:      true,
			wantOmitEmpty: false,
		},
		{
			// A genuine multi-type union also lands on RawMessage.
			name:          "non-required multi-type union omits",
			schema:        &openapi3.Schema{Type: &openapi3.Types{"number", "string"}},
			wantOmitEmpty: true,
		},
		{
			// nullable says the value may be null, not that the key must be
			// present; an optional nullable field is still omitted when unset.
			// An explicit json.RawMessage("null") survives omitempty (len 4).
			name:          "optional nullable object omits",
			schema:        &openapi3.Schema{Type: &openapi3.Types{"null", "object"}},
			wantOmitEmpty: true,
		},
		{
			// required + nullable is the one shape where the key must always
			// appear, possibly carrying null.
			name:          "required nullable object always emitted",
			schema:        &openapi3.Schema{Type: &openapi3.Types{"null", "object"}},
			required:      true,
			wantOmitEmpty: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			schema := openapi3.NewObjectSchema()
			schema.Properties = openapi3.Schemas{"field": {Value: tt.schema}}
			if tt.required {
				schema.Required = []string{"field"}
			}

			w.walkSchema(&openapi3.SchemaRef{Value: schema}, ir.RootKey("test___RawHolder"), "test", false)

			registered, ok := reg.lookupByName("TestRawHolder")
			require.True(t, ok)
			require.Len(t, registered.Fields, 1)

			got := registered.Fields[0]
			require.Equal(t, goTypeRawMessage, got.GoType)
			require.False(t, got.IsPointer, "RawMessage must not be wrapped in a pointer")
			require.Equal(t, tt.wantOmitEmpty, got.OmitEmpty)
		})
	}
}

// omitempty on a json.RawMessage does not lose an explicit null: nil is len 0
// and dropped, while `null` is len 4 and survives. Omitting omitempty is what
// conflates the two. This pins the encoding/json behavior the tag decision in
// walkProperties relies on.
func TestRawMessageOmitEmptyPreservesExplicitNull(t *testing.T) {
	t.Parallel()

	type holder struct {
		Field json.RawMessage `json:"field,omitempty"`
	}

	tests := []struct {
		name string
		raw  json.RawMessage
		want string
	}{
		{name: "absent", raw: nil, want: `{}`},
		{name: "explicit null preserved", raw: json.RawMessage("null"), want: `{"field":null}`},
		{name: "value preserved", raw: json.RawMessage(`{"a":1}`), want: `{"field":{"a":1}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := json.Marshal(holder{Field: tt.raw})
			require.NoError(t, err)
			require.JSONEq(t, tt.want, string(got))
		})
	}
}

// A nullable scalar is a pointer so nil can stand for null, but whether it
// carries omitempty follows `required` alone: an optional nullable field is
// omitted when unset, and only a required one keeps the bare tag so nil
// marshals as the explicit null the schema demands. Guards #1114.
func TestWalkerNullableScalarOmitEmpty(t *testing.T) {
	t.Parallel()

	nullBranch := &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{"null"}}}
	oneOfNullableString := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		{Value: openapi3.NewStringSchema()},
		nullBranch,
	}}
	typeSetNullableString := &openapi3.Schema{Type: &openapi3.Types{"null", "string"}}

	tests := []struct {
		name          string
		schema        *openapi3.Schema
		required      bool
		wantGoType    string
		wantPointer   bool
		wantOmitEmpty bool
	}{
		{
			name:          "optional plain string",
			schema:        openapi3.NewStringSchema(),
			wantGoType:    "*string",
			wantPointer:   true,
			wantOmitEmpty: true,
		},
		{
			name:          "required plain string",
			schema:        openapi3.NewStringSchema(),
			required:      true,
			wantGoType:    "string",
			wantOmitEmpty: false,
		},
		{
			name:          "optional oneOf-null string omits",
			schema:        oneOfNullableString,
			wantGoType:    "*string",
			wantPointer:   true,
			wantOmitEmpty: true,
		},
		{
			name:          "required oneOf-null string always emitted",
			schema:        oneOfNullableString,
			required:      true,
			wantGoType:    "*string",
			wantPointer:   true,
			wantOmitEmpty: false,
		},
		{
			name:          "optional type-set nullable string omits",
			schema:        typeSetNullableString,
			wantGoType:    "*string",
			wantPointer:   true,
			wantOmitEmpty: true,
		},
		{
			name:          "required type-set nullable string always emitted",
			schema:        typeSetNullableString,
			required:      true,
			wantGoType:    "*string",
			wantPointer:   true,
			wantOmitEmpty: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			schema := openapi3.NewObjectSchema()
			schema.Properties = openapi3.Schemas{"field": {Value: tt.schema}}
			if tt.required {
				schema.Required = []string{"field"}
			}

			w.walkSchema(&openapi3.SchemaRef{Value: schema}, ir.RootKey("test___NullableHolder"), "test", false)

			registered, ok := reg.lookupByName("TestNullableHolder")
			require.True(t, ok)
			require.Len(t, registered.Fields, 1)

			got := registered.Fields[0]
			require.Equal(t, tt.wantGoType, got.GoType)
			require.Equal(t, tt.wantPointer, got.IsPointer)
			require.Equal(t, tt.wantOmitEmpty, got.OmitEmpty)
		})
	}
}

func TestWalkerCycleDetection(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	// Simulate a self-referential schema (ErrorCause contains itself).
	schema := openapi3.NewObjectSchema()
	schema.Properties = openapi3.Schemas{
		"type":   &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		"reason": &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		"caused_by": &openapi3.SchemaRef{
			Ref:   "#/components/schemas/_common___ErrorCause",
			Value: schema, // self-reference
		},
	}
	schema.Required = []string{"type", "reason"}

	ref := &openapi3.SchemaRef{
		Ref:   "#/components/schemas/_common___ErrorCause",
		Value: schema,
	}
	got := w.walkSchema(ref, ir.RootKey("_common___ErrorCause"), "test", false)
	require.Equal(t, "ErrorCause", got)

	registered, ok := reg.lookupByName("ErrorCause")
	require.True(t, ok)
	require.True(t, registered.IsShared)

	fieldMap := make(map[string]goField)
	for _, f := range registered.Fields {
		fieldMap[f.JSONName] = f
	}
	require.Equal(t, "string", fieldMap["type"].GoType)
	require.Equal(t, "string", fieldMap["reason"].GoType)
	// Self-reference becomes a pointer to break the cycle.
	require.Equal(t, "*ErrorCause", fieldMap["caused_by"].GoType)
}

func TestWalkerUnderscoreCollisionDisambiguation(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

	// baseGoName strips leading underscores, so all three properties want the
	// Go name "Score". The non-underscore field keeps it; the underscore-
	// prefixed siblings disambiguate to unique "Raw"-suffixed names.
	schema := openapi3.NewObjectSchema()
	schema.Properties = openapi3.Schemas{
		"score":   &openapi3.SchemaRef{Value: openapi3.NewFloat64Schema()},
		"_score":  &openapi3.SchemaRef{Value: openapi3.NewFloat64Schema()},
		"__score": &openapi3.SchemaRef{Value: openapi3.NewFloat64Schema()},
	}

	ref := &openapi3.SchemaRef{Value: schema}
	got := w.walkSchema(ref, ir.RootKey("test___ScoreCollision"), "test", false)
	require.Equal(t, "TestScoreCollision", got)

	registered, ok := reg.lookupByName("TestScoreCollision")
	require.True(t, ok)
	require.Len(t, registered.Fields, 3)

	byJSON := make(map[string]string, len(registered.Fields))
	seenGo := make(map[string]string, len(registered.Fields))
	for _, f := range registered.Fields {
		if prev, dup := seenGo[f.GoName]; dup {
			t.Fatalf("duplicate Go field name %q (both %q and %q)", f.GoName, prev, f.JSONName)
		}
		seenGo[f.GoName] = f.JSONName
		byJSON[f.JSONName] = f.GoName
	}

	require.Equal(t, "Score", byJSON["score"], "non-underscore field claims the bare name")
	require.Equal(t, "ScoreRaw", byJSON["__score"])
	require.Equal(t, "ScoreRaw2", byJSON["_score"])
}

func TestIsSharedSchema(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		key  string
		want bool
	}{
		{name: "common", key: "_common___ShardStatistics", want: true},
		{name: "group._common", key: "nodes._common___NodesResponseBase", want: true},
		{name: "operation specific", key: "cluster.health___HealthResponseBody", want: false},
		{name: "no separator", key: "something", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isSharedSchema(ir.RootKey(tt.key)))
		})
	}
}

func TestRefToSchemaKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ref  string
		want string
	}{
		{name: "full ref", ref: "#/components/schemas/_common___ShardStatistics", want: "_common___ShardStatistics"},
		{name: "empty", ref: "", want: ""},
		{name: "no prefix", ref: "_common___X", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, refSchemaName(tt.ref))
		})
	}
}

func TestResolveSchemaAlias(t *testing.T) {
	t.Parallel()

	// Build a spec with: a two-hop alias chain (A -> B -> C, C terminal),
	// a self-cycle (Loop -> Loop), and a mutual cycle (Ping <-> Pong).
	alias := func(target string) *openapi3.SchemaRef {
		return &openapi3.SchemaRef{Ref: "#/components/schemas/" + target, Value: openapi3.NewObjectSchema()}
	}
	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		"grp___A":    alias("grp___B"),
		"grp___B":    alias("grp___C"),
		"grp___C":    &openapi3.SchemaRef{Value: openapi3.NewObjectSchema()},
		"grp___Loop": alias("grp___Loop"),
		"grp___Ping": alias("grp___Pong"),
		"grp___Pong": alias("grp___Ping"),
		// A component whose Ref is not a #/components/schemas/ ref (e.g. an
		// external or otherwise unparseable ref): refSchemaName returns "",
		// so resolution stops and returns the input key unchanged.
		"grp___External": {Ref: "https://example.com/schema.json#/X", Value: openapi3.NewObjectSchema()},
	}}}

	tests := []struct {
		name string
		key  string
		want string
	}{
		{name: "two-hop alias resolves to terminal", key: "grp___A", want: "grp___C"},
		{name: "one-hop alias resolves to terminal", key: "grp___B", want: "grp___C"},
		{name: "terminal schema unchanged", key: "grp___C", want: "grp___C"},
		{name: "unknown key unchanged", key: "grp___Missing", want: "grp___Missing"},
		{name: "self cycle returns input", key: "grp___Loop", want: "grp___Loop"},
		{name: "mutual cycle terminates", key: "grp___Ping", want: "grp___Ping"},
		{name: "non-schema ref returns input", key: "grp___External", want: "grp___External"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, resolveSchemaAlias(tt.key, spec))
		})
	}
}

func TestResolveSchemaAliasNilSpec(t *testing.T) {
	t.Parallel()
	require.Equal(t, "x", resolveSchemaAlias("x", nil))
	require.Equal(t, "x", resolveSchemaAlias("x", &openapi3.T{}))
}

func TestWalkerExtraKeys(t *testing.T) {
	t.Parallel()

	fixed := func() *openapi3.Schema {
		s := openapi3.NewObjectSchema()
		s.Properties = openapi3.Schemas{
			"boost":  &openapi3.SchemaRef{Value: openapi3.NewFloat64Schema()},
			"fields": &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		}
		return s
	}
	withExtras := func(s *openapi3.Schema, named bool) *openapi3.Schema {
		if named {
			s.PropertyNames = &openapi3.SchemaRef{Value: openapi3.NewStringSchema()}
		}
		s.AdditionalProperties = openapi3.AdditionalProperties{
			Schema: &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
		}
		return s
	}

	tests := []struct {
		name       string
		schemaKey  string // defaults to a schema key on the fieldKeyedSchemas allowlist
		schema     func() *openapi3.Schema
		wantKnown  []string
		wantGoName string
	}{
		{
			name:       "properties with propertyNames and additionalProperties",
			schema:     func() *openapi3.Schema { return withExtras(fixed(), true) },
			wantKnown:  []string{"boost", "fields"},
			wantGoName: "ExtraFields",
		},
		{
			name: "no fields property keeps the plain name",
			schema: func() *openapi3.Schema {
				s := openapi3.NewObjectSchema()
				s.Properties = openapi3.Schemas{"boost": &openapi3.SchemaRef{Value: openapi3.NewFloat64Schema()}}
				return withExtras(s, true)
			},
			wantKnown:  []string{"boost"},
			wantGoName: "Fields",
		},
		{
			name: "allOf member with propertyNames and additionalProperties",
			schema: func() *openapi3.Schema {
				s := &openapi3.Schema{}
				s.AllOf = openapi3.SchemaRefs{
					{Value: fixed()},
					{Value: withExtras(openapi3.NewObjectSchema(), true)},
				}
				return s
			},
			wantKnown:  []string{"boost", "fields"},
			wantGoName: "ExtraFields",
		},
		{
			name: "allOf ref member's keys are known",
			schema: func() *openapi3.Schema {
				base := openapi3.NewObjectSchema()
				base.Properties = openapi3.Schemas{
					"_name": &openapi3.SchemaRef{Value: openapi3.NewStringSchema()},
					"boost": &openapi3.SchemaRef{Value: openapi3.NewFloat64Schema()},
				}
				s := &openapi3.Schema{}
				s.AllOf = openapi3.SchemaRefs{
					{Ref: "#/components/schemas/_common___Base", Value: base},
					{Value: withExtras(openapi3.NewObjectSchema(), true)},
				}
				return s
			},
			wantKnown:  []string{"_name", "boost"},
			wantGoName: "Fields",
		},
		{
			name:      "schema off the allowlist gets no extra keys",
			schemaKey: "test___Obj",
			schema:    func() *openapi3.Schema { return withExtras(fixed(), true) },
		},
		{
			name:   "properties with additionalProperties but no propertyNames",
			schema: func() *openapi3.Schema { return withExtras(fixed(), false) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			schemaKey := tt.schemaKey
			if schemaKey == "" {
				schemaKey = "_common.query_dsl___TermsQuery"
			}
			name := w.walkSchema(&openapi3.SchemaRef{Value: tt.schema()}, ir.RootKey(schemaKey), "test", false)
			registered, ok := reg.lookupByName(name)
			require.True(t, ok)

			if tt.wantGoName == "" {
				require.Nil(t, registered.ExtraKeys)
				return
			}
			require.NotNil(t, registered.ExtraKeys)
			// A declared "fields" property forces the map field to be renamed.
			require.Equal(t, tt.wantGoName, registered.ExtraKeys.GoName)
			require.Equal(t, "string", registered.ExtraKeys.ValueType)
			require.Equal(t, tt.wantKnown, registered.ExtraKeys.Known)
		})
	}
}

func TestWalkerExtraKeysAggregate(t *testing.T) {
	t.Parallel()

	aggRef := func() *openapi3.SchemaRef {
		return &openapi3.SchemaRef{Ref: aggregateSchemaRef, Value: openapi3.NewObjectSchema()}
	}
	bucket := func() *openapi3.Schema {
		s := openapi3.NewObjectSchema()
		s.Properties = openapi3.Schemas{"doc_count": &openapi3.SchemaRef{Value: openapi3.NewInt64Schema()}}
		return s
	}

	tests := []struct {
		name   string
		schema func() *openapi3.Schema
		want   bool
	}{
		{
			name: "additionalProperties of Aggregate",
			schema: func() *openapi3.Schema {
				s := bucket()
				s.AdditionalProperties = openapi3.AdditionalProperties{Schema: aggRef()}
				return s
			},
			want: true,
		},
		{
			name: "unevaluatedProperties of Aggregate on an allOf",
			schema: func() *openapi3.Schema {
				s := &openapi3.Schema{AllOf: openapi3.SchemaRefs{{Value: bucket()}}}
				s.UnevaluatedProperties = openapi3.BoolSchema{Schema: aggRef()}
				return s
			},
			want: true,
		},
		{
			name: "additionalProperties of another schema without propertyNames",
			schema: func() *openapi3.Schema {
				s := bucket()
				s.AdditionalProperties = openapi3.AdditionalProperties{
					Schema: &openapi3.SchemaRef{Ref: "#/components/schemas/_common___Other", Value: openapi3.NewObjectSchema()},
				}
				return s
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}

			name := w.walkSchema(&openapi3.SchemaRef{Value: tt.schema()}, ir.RootKey("test___Bucket"), "test", false)
			registered, ok := reg.lookupByName(name)
			require.True(t, ok)

			if !tt.want {
				require.Nil(t, registered.ExtraKeys)
				return
			}
			require.NotNil(t, registered.ExtraKeys)
			require.Equal(t, "Aggregations", registered.ExtraKeys.GoName)
			require.Equal(t, "CommonAggregationsAggregate", registered.ExtraKeys.ValueType)
			require.True(t, registered.ExtraKeys.RawValue)
			require.Equal(t, []string{"doc_count"}, registered.ExtraKeys.Known)
		})
	}
}

// TestWalkerKeepsPathsThatJoinAlikeDistinct: two schemas reached by different
// paths are different schemas, even where their paths join to the same string.
// Each path registers under its own key, and since the two derive one Go name,
// the second is recorded as a name collision and its field falls back to raw
// JSON rather than taking the first path's type, which describes another field.
func TestWalkerKeepsPathsThatJoinAlikeDistinct(t *testing.T) {
	t.Parallel()

	object := func(prop string) *openapi3.SchemaRef {
		s := openapi3.NewObjectSchema()
		s.Properties = openapi3.Schemas{prop: {Value: openapi3.NewStringSchema()}}
		return &openapi3.SchemaRef{Value: s}
	}
	array := func(items *openapi3.SchemaRef) *openapi3.SchemaRef {
		return &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeArray}, Items: items}}
	}

	tests := []struct {
		name string
		// first and second are the parent's two properties, walked in this order.
		firstName, secondName string
		first, second         *openapi3.SchemaRef
		// firstKey and secondKey are the keys each nested object registers under.
		firstKey, secondKey ir.SchemaKey
	}{
		{
			name:      "the index of a property routing and a property named routing.index",
			firstName: "routing", first: &openapi3.SchemaRef{Value: &openapi3.Schema{
				Type:       &openapi3.Types{openapi3.TypeObject},
				Properties: openapi3.Schemas{"index": object("a")},
			}},
			secondName: "routing.index", second: object("b"),
			firstKey:  ir.RootKey("_common___Parent").Property("routing").Property("index"),
			secondKey: ir.RootKey("_common___Parent").Property("routing.index"),
		},
		{
			name:      "the items of a property foo and a property named fooItem",
			firstName: "foo", first: array(object("a")),
			secondName: "fooItem", second: object("b"),
			firstKey:  ir.RootKey("_common___Parent").Property("foo").Item(),
			secondKey: ir.RootKey("_common___Parent").Property("fooItem"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.firstKey.String(), tt.secondKey.String(), "the case must join alike to test anything")
			require.NotEqual(t, tt.firstKey, tt.secondKey)

			parent := openapi3.NewObjectSchema()
			parent.Properties = openapi3.Schemas{tt.firstName: tt.first, tt.secondName: tt.second}
			// walkProperties visits properties in sorted order, so name them to
			// match the order this case describes.
			require.Less(t, tt.firstName, tt.secondName, "the first property must sort first")

			reg := newTypeRegistry(opensearchAPIPkgName)
			w := &walker{registry: reg, spec: &openapi3.T{}, inFlight: make(set[ir.SchemaKey])}
			w.walkSchema(&openapi3.SchemaRef{Value: parent}, ir.RootKey("_common___Parent"), "test", false)

			firstType, ok := reg.lookup(tt.firstKey)
			require.True(t, ok, "the first path must register its own type")
			require.Equal(t, []string{"a"}, jsonNames(firstType.Fields))

			_, ok = reg.lookup(tt.secondKey)
			require.False(t, ok, "the second path must not be handed the first path's type")
			require.Len(t, reg.collisions, 1, "the clash of derived names must be recorded")
			require.Equal(t, nameCollision{Name: firstType.Name, KeptRef: tt.firstKey, DroppedRef: tt.secondKey}, reg.collisions[0])

			parentType, ok := reg.lookup(ir.RootKey("_common___Parent"))
			require.True(t, ok)
			idx := slices.IndexFunc(parentType.Fields, func(f goField) bool { return f.JSONName == tt.secondName })
			require.NotEqual(t, -1, idx, "the parent must have the second property")
			require.Equal(t, goTypeRawMessage, parentType.Fields[idx].GoType, "the second field must not take the first path's type")
		})
	}
}

// jsonNames returns the JSON names of fields, in order.
func jsonNames(fields []goField) []string {
	names := make([]string, 0, len(fields))
	for _, f := range fields {
		names = append(names, f.JSONName)
	}
	return names
}
