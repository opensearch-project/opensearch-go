// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

// constBranch builds a {type: string, const: v} oneOf branch, optionally
// carrying version extensions, mirroring the bundled spec's NodeRole shape.
func constBranch(v, desc string, ext map[string]any) *openapi3.SchemaRef {
	s := &openapi3.Schema{
		Type:        &openapi3.Types{openapi3.TypeString},
		Const:       v,
		Description: desc,
	}
	if ext != nil {
		s.Extensions = ext
	}
	return &openapi3.SchemaRef{Value: s}
}

// constValueList projects the wire values out of a []constEnumValue in order,
// for asserting against an expected value slice.
func constValueList(consts []constEnumValue) []string {
	values := make([]string, len(consts))
	for i, cv := range consts {
		values[i] = cv.Value
	}
	return values
}

func TestEnumParser_ConstOneOf(t *testing.T) {
	t.Parallel()

	t.Run("collects values and descriptions in order", func(t *testing.T) {
		t.Parallel()
		schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
			constBranch("data_hot", "hot data", nil),
			constBranch("ml", "machine learning", nil),
		}}
		got, shape := enumParser{}.constOneOf("NodeRole", ir.RootKey("_common___NodeRole"), schema)
		require.Equal(t, enumShapeConst, shape)
		require.Equal(t, []constEnumValue{
			{Value: "data_hot", Description: "hot data"},
			{Value: "ml", Description: "machine learning"},
		}, got)
	})

	t.Run("dedups values colliding on the same const name, keeping the first", func(t *testing.T) {
		t.Parallel()
		// NodeRole lists `search` twice across a version boundary; at the default
		// (all) range both survive, so the const-name dedup must keep one.
		schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
			constBranch("search", "pre-3.0 search", map[string]any{extVersionRemoved: "3.0"}),
			constBranch("search", "3.0 search", map[string]any{extVersionAdded: "3.0"}),
		}}
		var warn strings.Builder
		got, shape := enumParser{warnW: &warn}.constOneOf("NodeRole", ir.RootKey("_common___NodeRole"), schema)
		require.Equal(t, enumShapeConst, shape)
		require.Len(t, got, 1)
		require.Equal(t, "search", got[0].Value)
		require.Equal(t, "pre-3.0 search", got[0].Description)
		// True duplicate (identical value): no distinct-value warning.
		require.Empty(t, warn.String())
	})

	t.Run("distinct casings collide; canonical wins and the drop is reported", func(t *testing.T) {
		t.Parallel()
		// TranslogDurability lists ASYNC and async as distinct values that
		// PascalCase to the same const; the first-listed (ASYNC) wins.
		schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
			constBranch("ASYNC", "upper", nil),
			constBranch("async", "lower", nil),
		}}
		var warn strings.Builder
		got, shape := enumParser{warnW: &warn}.constOneOf("IndicesTranslogDurability", ir.RootKey("indices._common___TranslogDurability"), schema)
		require.Equal(t, enumShapeConst, shape)
		require.Len(t, got, 1)
		require.Equal(t, "ASYNC", got[0].Value)
		require.Contains(t, warn.String(), `value "async" dropped`)
	})

	t.Run("version-filters branches outside the range", func(t *testing.T) {
		t.Parallel()
		// warm was added in 3.0; a max-version below that drops it.
		schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
			constBranch("data", "data", nil),
			constBranch("warm", "warm", map[string]any{extVersionAdded: "3.0"}),
		}}
		vr, err := ParseVersionRange("epoch", "2.19", "epoch", false)
		require.NoError(t, err)
		got, shape := enumParser{vr: vr}.constOneOf("NodeRole", ir.RootKey("_common___NodeRole"), schema)
		require.Equal(t, enumShapeConst, shape)
		require.Len(t, got, 1)
		require.Equal(t, "data", got[0].Value)
	})

	t.Run("rejects non-const shapes", func(t *testing.T) {
		t.Parallel()
		// A union of plain string + integer is not a const-oneOf.
		schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
			{Value: openapi3.NewStringSchema()},
			{Value: openapi3.NewIntegerSchema()},
		}}
		_, shape := enumParser{}.constOneOf("X", ir.RootKey("x___X"), schema)
		require.Equal(t, enumShapeNone, shape)
	})

	t.Run("honors the deny-list", func(t *testing.T) {
		t.Parallel()
		schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{constBranch("a", "", nil)}}
		key := ir.RootKey("x___Denied")
		// Clone the real deny-list as a starting point and add to the copy, so the
		// test exercises deny behavior without mutating the package global (which
		// other parallel tests read).
		deny := stringEnumDenyList.clone()
		deny.add(key)
		_, shape := enumParser{deny: deny}.constOneOf("Denied", key, schema)
		require.Equal(t, enumShapeNone, shape)
	})
}

// TestEnumParser_RejectsUnusableInput pins the inputs the parser drops rather
// than emitting: a value that yields no Go identifier is skipped with a note
// (and leaves no enum when it is the only one), and a malformed branch rejects
// the schema. Each shape is checked through both the strict and param paths.
func TestEnumParser_RejectsUnusableInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		schema   *openapi3.Schema
		want     []string
		wantWarn string
	}{
		{
			name:     "value with no identifier is skipped with a note",
			schema:   &openapi3.Schema{OneOf: openapi3.SchemaRefs{constBranch("_", "", nil), constBranch("open", "", nil)}},
			want:     []string{"open"},
			wantWarn: `value "_" skipped`,
		},
		{
			name:     "only an unusable value leaves no enum",
			schema:   &openapi3.Schema{OneOf: openapi3.SchemaRefs{constBranch("a b", "", nil)}},
			wantWarn: `value "a b" skipped`,
		},
		{name: "nil branch", schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{nil}}},
		{name: "branch with no value", schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{{}}}},
		{name: "nil schema", schema: nil},
	}
	for _, tt := range tests {
		for _, allowParam := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/allowParam=%t", tt.name, allowParam), func(t *testing.T) {
				t.Parallel()
				var warn strings.Builder
				got, shape := enumParser{warnW: &warn}.parse("X", ir.RootKey("x___X"), tt.schema, allowParam)
				if tt.want == nil {
					require.Equal(t, enumShapeNone, shape)
					require.Nil(t, got)
				} else {
					require.NotEqual(t, enumShapeNone, shape)
					require.Equal(t, tt.want, constValueList(got))
				}
				if tt.wantWarn != "" {
					require.Contains(t, warn.String(), tt.wantWarn)
				}
			})
		}
	}
}

// TestWalkerStringEnumConst pins the walker path: a $ref to a const-oneOf schema
// registers a shared, string-backed enum and the field resolves to its Go name.
func TestWalkerStringEnumConst(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	spec := &openapi3.T{
		Components: &openapi3.Components{
			Schemas: openapi3.Schemas{
				"_common___NodeRole": &openapi3.SchemaRef{Value: &openapi3.Schema{
					Description: "The role assigned to the node.",
					OneOf: openapi3.SchemaRefs{
						constBranch("data", "data node", nil),
						constBranch("search", "pre-3.0", map[string]any{extVersionRemoved: "3.0"}),
						constBranch("search", "3.0", map[string]any{extVersionAdded: "3.0"}),
					},
				}},
			},
		},
	}
	w := &walker{registry: reg, spec: spec, inFlight: make(set[ir.SchemaKey])}

	ref := &openapi3.SchemaRef{Ref: "#/components/schemas/_common___NodeRole", Value: spec.Components.Schemas["_common___NodeRole"].Value}
	got := w.walkSchema(ref, ir.RootKey("somefield"), "nodes", true)
	require.Equal(t, "NodeRole", got)

	registered, ok := reg.lookup(ir.RootKey("_common___NodeRole"))
	require.True(t, ok)
	require.True(t, registered.IsStringEnum)
	require.True(t, registered.IsShared)
	// The duplicate `search` collapses to a single value. EnumConsts preserves
	// declaration order, so compare the projected values directly (no sorting).
	require.Equal(t, []string{"data", "search"}, constValueList(registered.EnumConsts))
	require.Equal(t, "The role assigned to the node.", registered.Comment)
}

// TestTypeQueryParamEnums pins the query-param path: a $ref query param to a
// const-oneOf schema is retyped to the enum's Go name, marked for the string()
// serialization cast, and the enum type is registered (even when the enum is
// reached only through a query parameter).
func TestTypeQueryParamEnums(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	spec := &openapi3.T{
		Components: &openapi3.Components{
			Schemas: openapi3.Schemas{
				"_common___TimeUnit": &openapi3.SchemaRef{Value: &openapi3.Schema{
					OneOf: openapi3.SchemaRefs{
						constBranch("d", "days", nil),
						constBranch("h", "hours", nil),
					},
				}},
			},
		},
	}
	ops := []apiOperation{{
		Group: "cat.nodes",
		QueryParams: []apiQueryParam{
			{ParamName: "time", GoName: "Time", GoType: "string", SchemaRef: ir.RootKey("_common___TimeUnit")},
			{ParamName: "bytes", GoName: "Bytes", GoType: "string", SchemaRef: ir.RootKey("")},
		},
	}}

	typeQueryParamEnums(ops, spec, reg, VersionRange{})

	time := ops[0].QueryParams[0]
	require.Equal(t, "TimeUnit", time.GoType)
	require.True(t, time.IsStringEnum)

	// A param without a const-oneOf ref is left untouched.
	bytes := ops[0].QueryParams[1]
	require.Equal(t, "string", bytes.GoType)
	require.False(t, bytes.IsStringEnum)

	// The enum type is registered as a shared string enum.
	registered, ok := reg.lookup(ir.RootKey("_common___TimeUnit"))
	require.True(t, ok)
	require.True(t, registered.IsStringEnum)
	require.Equal(t, []string{"d", "h"}, constValueList(registered.EnumConsts))
}

// enumBranch builds a {type: string, enum: [values...]} oneOf branch, the
// bundled spec's ByteUnit/HealthStatus spelling for several wire values in one
// branch.
func enumBranch(values ...string) *openapi3.SchemaRef {
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	return &openapi3.SchemaRef{Value: &openapi3.Schema{
		Type: &openapi3.Types{openapi3.TypeString},
		Enum: enum,
	}}
}

// boolBranch builds the {type: boolean} oneOf branch Refresh carries next to its
// string consts.
func boolBranch() *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeBoolean}}}
}

// TestEnumParser_ParamShape pins the enumShapeParam spellings: a top-level
// string enum, oneOf branches carrying enum lists, and a boolean branch next to
// string consts. constOneOf must keep rejecting all of them.
func TestEnumParser_ParamShape(t *testing.T) {
	t.Parallel()

	topLevel := &openapi3.Schema{
		Type:        &openapi3.Types{openapi3.TypeString},
		Enum:        []any{"asc", "desc"},
		Description: "Sort order.",
	}
	byteUnit := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		constBranch("b", "bytes", nil),
		enumBranch("kb", "k"),
	}}
	refresh := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		boolBranch(),
		constBranch("false", "", nil),
		constBranch("true", "", nil),
		constBranch("wait_for", "", nil),
	}}
	health := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		enumBranch("green", "GREEN"),
		enumBranch("red"),
	}}

	boolOnly := &openapi3.Schema{OneOf: openapi3.SchemaRefs{boolBranch()}}

	described := &openapi3.Schema{
		Type:        &openapi3.Types{openapi3.TypeString},
		Enum:        []any{"asc", "desc"},
		Description: "Sort order.",
		Extensions: map[string]any{extEnumDescriptions: map[string]any{
			"asc":  "Smallest first.",
			"desc": "Largest first.",
			"up":   "Not a value.",
		}},
	}

	tests := []struct {
		name     string
		schema   *openapi3.Schema
		wantOK   bool
		want     []string
		wantDocs []string
		wantWarn string
	}{
		{
			name: "top-level enum leaves values undocumented", schema: topLevel, wantOK: true,
			want: []string{"asc", "desc"}, wantDocs: []string{"", ""},
		},
		{
			name: "x-enum-descriptions documents each value", schema: described, wantOK: true,
			want: []string{"asc", "desc"}, wantDocs: []string{"Smallest first.", "Largest first."},
			wantWarn: `x-enum-descriptions names "up"`,
		},
		{name: "enum-carrying oneOf branches", schema: byteUnit, wantOK: true, want: []string{"b", "kb", "k"}},
		{name: "boolean branch skipped", schema: refresh, wantOK: true, want: []string{"false", "true", "wait_for"}},
		{name: "case-only duplicate keeps the first", schema: health, wantOK: true, want: []string{"green", "red"}, wantWarn: `"GREEN" dropped`},
		{name: "boolean-only schema is not an enum", schema: boolOnly},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var warn strings.Builder
			got, shape := enumParser{warnW: &warn}.parse("X", ir.RootKey("x___X"), tt.schema, true)
			ok := shape != enumShapeNone
			require.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			require.Equal(t, tt.want, constValueList(got))
			if tt.wantDocs != nil {
				docs := make([]string, len(got))
				for i, v := range got {
					docs[i] = v.Description
				}
				require.Equal(t, tt.wantDocs, docs)
			}
			if tt.wantWarn != "" {
				require.Contains(t, warn.String(), tt.wantWarn)
			}

			_, strictShape := enumParser{}.constOneOf("X", ir.RootKey("x___X"), tt.schema)
			require.Equal(t, enumShapeNone, strictShape)
		})
	}
}

// refreshEnumSpec returns a spec holding the bool-or-const Refresh enum, a
// shape only query params accept.
func refreshEnumSpec() *openapi3.T {
	return &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		"_common___Refresh": &openapi3.SchemaRef{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
			boolBranch(),
			constBranch("true", "", nil),
			constBranch("wait_for", "", nil),
		}}},
	}}}
}

// TestTypeQueryParamEnums_Aliases pins the alias path: enum shapes only
// query params accept become `type X = string` aliases, and an
// array-or-single enum param becomes a slice of the alias.
func TestTypeQueryParamEnums_Aliases(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	arrayOf := func(key string) *openapi3.SchemaRef {
		return &openapi3.SchemaRef{Value: &openapi3.Schema{
			Type:  &openapi3.Types{openapi3.TypeArray},
			Items: &openapi3.SchemaRef{Ref: "#/components/schemas/" + key, Value: nil},
		}}
	}
	expand := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		constBranch("open", "", nil),
		constBranch("closed", "", nil),
	}}
	spec := refreshEnumSpec()
	spec.Components.Schemas["_common___ExpandWildcard"] = &openapi3.SchemaRef{Value: expand}
	spec.Components.Schemas["_common___ExpandWildcards"] = &openapi3.SchemaRef{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		{Ref: "#/components/schemas/_common___ExpandWildcard", Value: expand},
		arrayOf("_common___ExpandWildcard"),
	}}}
	ops := []apiOperation{{
		Group: "indices.refresh",
		QueryParams: []apiQueryParam{
			{ParamName: "refresh", GoName: "Refresh", GoType: "string", SchemaRef: ir.RootKey("_common___Refresh")},
			{
				ParamName: "expand_wildcards", GoName: "ExpandWildcards", GoType: "[]string", IsList: true,
				SchemaRef: ir.RootKey("_common___ExpandWildcards"),
			},
		},
	}}

	typeQueryParamEnums(ops, spec, reg, VersionRange{})

	refresh := ops[0].QueryParams[0]
	require.Equal(t, "Refresh", refresh.GoType)
	require.True(t, refresh.IsStringEnum)
	registered, ok := reg.lookup(ir.RootKey("_common___Refresh"))
	require.True(t, ok)
	require.True(t, registered.IsAlias)
	require.Equal(t, []string{"true", "wait_for"}, constValueList(registered.EnumConsts))

	expandParam := ops[0].QueryParams[1]
	require.Equal(t, "[]ExpandWildcard", expandParam.GoType)
	require.True(t, expandParam.IsList)
	elem, ok := reg.lookup(ir.RootKey("_common___ExpandWildcard"))
	require.True(t, ok)
	require.True(t, elem.IsAlias)
}

// TestTypeListParamEnum_LeavesStringSlice pins the list-param shapes that stay
// []string. The compatibility case: an element enum a response or body walk
// registered first is a defined type, and a slice of it would reject a caller's
// plain []string, so the param is not retyped.
func TestTypeListParamEnum_LeavesStringSlice(t *testing.T) {
	t.Parallel()

	expand := &openapi3.Schema{OneOf: openapi3.SchemaRefs{constBranch("open", "", nil), constBranch("closed", "", nil)}}
	const elemRef = "#/components/schemas/_common___ExpandWildcard"
	arrayOf := func(items *openapi3.SchemaRef) *openapi3.SchemaRef {
		return &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeArray}, Items: items}}
	}
	// refList is a list param whose array branch references the element enum.
	refList := &openapi3.Schema{OneOf: openapi3.SchemaRefs{arrayOf(&openapi3.SchemaRef{Ref: elemRef})}}

	tests := []struct {
		name   string
		list   *openapi3.Schema
		schema openapi3.Schemas
		setup  func(w *walker)
	}{
		{
			name:   "element already a defined type",
			list:   refList,
			schema: openapi3.Schemas{"_common___ExpandWildcard": {Value: expand}},
			setup: func(w *walker) {
				_, ok := w.resolveStringEnumConst(ir.RootKey("_common___ExpandWildcard"), expand, "", false)
				require.True(t, ok)
			},
		},
		{name: "no array branch", list: &openapi3.Schema{OneOf: openapi3.SchemaRefs{constBranch("open", "", nil)}}},
		{name: "array of inline items", list: &openapi3.Schema{OneOf: openapi3.SchemaRefs{arrayOf(&openapi3.SchemaRef{Value: expand})}}},
		{name: "element ref missing from components", list: refList},
		{
			name:   "element is not an enum",
			list:   refList,
			schema: openapi3.Schemas{"_common___ExpandWildcard": {Value: openapi3.NewIntegerSchema()}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			schemas := openapi3.Schemas{}
			maps.Copy(schemas, tt.schema)
			w := &walker{
				registry: newTypeRegistry(opensearchAPIPkgName),
				spec:     &openapi3.T{Components: &openapi3.Components{Schemas: schemas}},
				inFlight: make(set[ir.SchemaKey]),
			}
			if tt.setup != nil {
				tt.setup(w)
			}
			w.paramPass = true
			qp := &apiQueryParam{ParamName: "expand_wildcards", GoName: "ExpandWildcards", GoType: "[]string", IsList: true}
			typeListParamEnum(w, qp, tt.list, "search")
			require.Equal(t, "[]string", qp.GoType)
			require.False(t, qp.IsStringEnum)
		})
	}
}

// TestTypeQueryParamEnums_StrictScalarStaysNamed pins that a strict-shape enum
// reached only through a scalar param keeps its named type: only new shapes and
// list elements become aliases.
func TestTypeQueryParamEnums_StrictScalarStaysNamed(t *testing.T) {
	t.Parallel()

	named := newTypeRegistry(opensearchAPIPkgName)
	namedSpec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		"_common___TimeUnit": &openapi3.SchemaRef{Value: &openapi3.Schema{OneOf: openapi3.SchemaRefs{constBranch("d", "", nil)}}},
	}}}
	namedOps := []apiOperation{{Group: "cat.nodes", QueryParams: []apiQueryParam{
		{ParamName: "time", GoName: "Time", GoType: "string", SchemaRef: ir.RootKey("_common___TimeUnit")},
	}}}
	typeQueryParamEnums(namedOps, namedSpec, named, VersionRange{})
	timeUnit, ok := named.lookup(ir.RootKey("_common___TimeUnit"))
	require.True(t, ok)
	require.False(t, timeUnit.IsAlias)
}

// TestResolveStringEnumConst_ResponseWalkUnchanged pins that a response/body
// walk of a param-only enum shape keeps its plain string type.
func TestResolveStringEnumConst_ResponseWalkUnchanged(t *testing.T) {
	t.Parallel()

	spec := refreshEnumSpec()
	w := &walker{registry: newTypeRegistry(opensearchAPIPkgName), spec: spec, inFlight: make(set[ir.SchemaKey])}
	refresh := spec.Components.Schemas["_common___Refresh"].Value
	_, isEnum := w.resolveStringEnumConst(ir.RootKey("_common___Refresh"), refresh, "indices", false)
	require.False(t, isEnum)
}

// TestTypeQueryParamEnums_GlobalFormat pins that an enum referenced only by a
// global query parameter (dropped from op.QueryParams because it lives on the
// shared DebugParams struct) is still registered as a shared string alias, and
// that no per-operation param is added or retyped.
func TestTypeQueryParamEnums_GlobalFormat(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	formatEnum := &openapi3.Schema{
		Type: &openapi3.Types{openapi3.TypeString},
		Enum: []any{"text", "json"},
	}
	formatParam := &openapi3.ParameterRef{Value: &openapi3.Parameter{
		Name: "format",
		In:   "query",
		Schema: &openapi3.SchemaRef{
			Ref:   "#/components/schemas/_common___CatResponseFormat",
			Value: formatEnum,
		},
	}}
	// A non-global query param with a $ref schema must not be registered by the
	// global pass.
	otherParam := &openapi3.ParameterRef{Value: &openapi3.Parameter{
		Name: "other",
		In:   "query",
		Schema: &openapi3.SchemaRef{
			Ref:   "#/components/schemas/_common___Other",
			Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeString}, Enum: []any{"a"}},
		},
	}}
	paths := openapi3.NewPaths()
	paths.Set("/_cat/example", &openapi3.PathItem{
		Parameters: openapi3.Parameters{formatParam},
		Get:        &openapi3.Operation{Parameters: openapi3.Parameters{otherParam}},
	})
	spec := &openapi3.T{
		Paths: paths,
		Components: &openapi3.Components{Schemas: openapi3.Schemas{
			"_common___CatResponseFormat": &openapi3.SchemaRef{Value: formatEnum},
			"_common___Other":             otherParam.Value.Schema,
		}},
	}
	ops := []apiOperation{{Group: "cat.example"}}

	typeQueryParamEnums(ops, spec, reg, VersionRange{})

	require.Empty(t, ops[0].QueryParams)
	registered, ok := reg.lookup(ir.RootKey("_common___CatResponseFormat"))
	require.True(t, ok)
	require.Equal(t, "CatRespFormat", registered.Name)
	require.True(t, registered.IsShared)
	require.True(t, registered.IsAlias)
	require.Equal(t, []string{"text", "json"}, constValueList(registered.EnumConsts))
	_, ok = reg.lookup(ir.RootKey("_common___Other"))
	require.False(t, ok)
}

// TestTypeQueryParamEnums_GlobalFormatOrder pins that global-param enums are
// registered in sorted path order, so emission order does not depend on Go's
// randomized map iteration. Paths are set in reverse so insertion order cannot
// pass the test by accident; the loop repeats to give a random order a chance
// to show.
func TestTypeQueryParamEnums_GlobalFormatOrder(t *testing.T) {
	t.Parallel()

	formatParam := func(key string) *openapi3.ParameterRef {
		return &openapi3.ParameterRef{Value: &openapi3.Parameter{
			Name:   "format",
			In:     "query",
			Schema: &openapi3.SchemaRef{Ref: "#/components/schemas/" + key},
		}}
	}
	keys := []string{"_common___AFormat", "_common___BFormat", "_common___CFormat", "_common___DFormat"}
	schemas := openapi3.Schemas{}
	paths := openapi3.NewPaths()
	for i, key := range slices.Backward(keys) {
		schemas[key] = &openapi3.SchemaRef{Value: &openapi3.Schema{
			Type: &openapi3.Types{openapi3.TypeString},
			Enum: []any{"x"},
		}}
		paths.Set(fmt.Sprintf("/p%d", i), &openapi3.PathItem{Parameters: openapi3.Parameters{formatParam(key)}})
	}
	spec := &openapi3.T{Paths: paths, Components: &openapi3.Components{Schemas: schemas}}
	wantOrder := make([]ir.SchemaKey, 0, len(keys))
	for _, key := range keys {
		wantOrder = append(wantOrder, ir.RootKey(key))
	}

	for range 20 {
		reg := newTypeRegistry(opensearchAPIPkgName)
		typeQueryParamEnums(nil, spec, reg, VersionRange{})
		require.Equal(t, wantOrder, reg.order)
	}
}

// integerBranch builds a {type: integer} oneOf branch.
func integerBranch() *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeInteger}}}
}

// oneOfBranch wraps branches in a nested oneOf schema, the spelling of the
// spec's StringifiedInteger, WaitForActiveShardOptions and SlicesCalculation.
func oneOfBranch(branches ...*openapi3.SchemaRef) *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Value: &openapi3.Schema{OneOf: branches}}
}

// nullBranch builds a {type: null} oneOf branch.
func nullBranch() *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeNull}}}
}

// stringPatternBranch builds the {type: string, pattern} branch next to an
// integer inside StringifiedInteger.
func stringPatternBranch() *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeString}, Pattern: `^[+-]?\d+$`}}
}

// TestEnumParser_IntOrConst pins the enumShapeIntOrConst shape: exactly
// one integer branch (directly or inside a nested oneOf) beside at least one
// const branch (directly or inside a nested oneOf, null skipped).
func TestEnumParser_IntOrConst(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		schema *openapi3.Schema
		want   []string
		wantOK bool
	}{
		{
			name: "wait_for_active_shards shape",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
				oneOfBranch(integerBranch(), stringPatternBranch()),
				oneOfBranch(constBranch("all", "", nil), nullBranch()),
			}},
			want:   []string{"all"},
			wantOK: true,
		},
		{
			name: "slices shape",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
				integerBranch(),
				oneOfBranch(constBranch("auto", "", nil)),
			}},
			want:   []string{"auto"},
			wantOK: true,
		},
		{
			name: "no integer branch",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
				oneOfBranch(constBranch("all", "", nil)),
				constBranch("auto", "", nil),
			}},
		},
		{
			name: "no const branch",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
				integerBranch(),
				nullBranch(),
			}},
		},
		{
			name: "two integer branches",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
				integerBranch(),
				oneOfBranch(integerBranch(), stringPatternBranch()),
				constBranch("auto", "", nil),
			}},
		},
		{
			name:   "no oneOf",
			schema: &openapi3.Schema{Type: &openapi3.Types{openapi3.TypeInteger}},
		},
		{name: "nil schema", schema: nil},
		{name: "nil branch", schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{integerBranch(), nil}}},
		{
			// The keyword branch is a plain string, not a const, so the keyword
			// parse rejects it even though the integer branch is present.
			name: "keyword branch is not a const",
			schema: &openapi3.Schema{OneOf: openapi3.SchemaRefs{
				integerBranch(),
				{Value: openapi3.NewStringSchema()},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, shape := enumParser{}.intOrConst("X", ir.RootKey("_common___X"), tt.schema)
			ok := shape != enumShapeNone
			require.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				require.Equal(t, tt.want, constValueList(got))
			} else {
				require.Nil(t, got)
			}
		})
	}
}

// TestTypeQueryParamEnums_IntOrConst pins that an int-or-keyword query param is
// retyped to an alias that carries a Count constructor, and that the response
// and body walks leave the same schema untyped.
func TestTypeQueryParamEnums_IntOrConst(t *testing.T) {
	t.Parallel()

	schema := &openapi3.Schema{OneOf: openapi3.SchemaRefs{
		oneOfBranch(integerBranch(), stringPatternBranch()),
		oneOfBranch(constBranch("all", "", nil), nullBranch()),
	}}
	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{
		"_common___WaitForActiveShards": &openapi3.SchemaRef{Value: schema},
	}}}
	reg := newTypeRegistry(opensearchAPIPkgName)
	ops := []apiOperation{{
		Group: "index",
		QueryParams: []apiQueryParam{
			{
				ParamName: "wait_for_active_shards", GoName: "WaitForActiveShards", GoType: "string",
				SchemaRef: ir.RootKey("_common___WaitForActiveShards"),
			},
		},
	}}

	typeQueryParamEnums(ops, spec, reg, VersionRange{})

	qp := ops[0].QueryParams[0]
	require.Equal(t, "WaitForActiveShards", qp.GoType)
	require.True(t, qp.IsStringEnum)
	registered, ok := reg.lookup(ir.RootKey("_common___WaitForActiveShards"))
	require.True(t, ok)
	require.True(t, registered.IsAlias)
	require.True(t, registered.HasCount)
	require.Equal(t, []string{"all"}, constValueList(registered.EnumConsts))

	// A non-param walker does not type the schema.
	other := newTypeRegistry(opensearchAPIPkgName)
	w := &walker{registry: other, spec: spec, inFlight: make(set[ir.SchemaKey]), vrange: VersionRange{}}
	_, typed := w.resolveStringEnumConst(ir.RootKey("_common___WaitForActiveShards"), schema, "index", false)
	require.False(t, typed)
}

// TestTypeQueryParamEnums_ParamNamesAndDefault pins that each enum type records
// the sorted, deduplicated wire names of the query params that use it, and the
// schema default.
func TestTypeQueryParamEnums_ParamNamesAndDefault(t *testing.T) {
	t.Parallel()

	reg := newTypeRegistry(opensearchAPIPkgName)
	spec := &openapi3.T{
		Components: &openapi3.Components{
			Schemas: openapi3.Schemas{
				"_common___Refresh": &openapi3.SchemaRef{Value: &openapi3.Schema{
					Default: "false",
					OneOf: openapi3.SchemaRefs{
						constBranch("true", "", nil),
						constBranch("false", "", nil),
					},
				}},
				"_common___Level": &openapi3.SchemaRef{Value: &openapi3.Schema{
					OneOf: openapi3.SchemaRefs{constBranch("a", "", nil), constBranch("b", "", nil)},
				}},
			},
		},
	}
	ops := []apiOperation{
		{Group: "index", QueryParams: []apiQueryParam{
			{ParamName: "refresh", GoName: "Refresh", GoType: "string", SchemaRef: ir.RootKey("_common___Refresh")},
		}},
		{Group: "bulk", QueryParams: []apiQueryParam{
			{ParamName: "refresh", GoName: "Refresh", GoType: "string", SchemaRef: ir.RootKey("_common___Refresh")},
			{ParamName: "level", GoName: "Level", GoType: "string", SchemaRef: ir.RootKey("_common___Level")},
			{ParamName: "bulk_level", GoName: "BulkLevel", GoType: "string", SchemaRef: ir.RootKey("_common___Level")},
		}},
	}

	typeQueryParamEnums(ops, spec, reg, VersionRange{})

	tests := []struct {
		ref         string
		wantParams  []string
		wantDefault string
	}{
		{"_common___Refresh", []string{"refresh"}, "false"},
		{"_common___Level", []string{"bulk_level", "level"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			t.Parallel()
			got, ok := reg.lookup(ir.RootKey(tt.ref))
			require.True(t, ok)
			require.Equal(t, tt.wantParams, got.ParamNames)
			require.Equal(t, tt.wantDefault, got.Default)
		})
	}
}

// TestAddParamName_OnlyStringEnums pins that param names are recorded only on a
// registered string enum, so a struct type never gains a "query parameter" doc.
func TestAddParamName_OnlyStringEnums(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		typ   *goType
		ref   ir.SchemaKey
		wants []string
	}{
		{
			name: "string enum records the name", ref: ir.RootKey("r"), wants: []string{"refresh"},
			typ: &goType{Name: "Refresh", SchemaRef: ir.RootKey("r"), IsStringEnum: true},
		},
		{name: "non-enum type is left alone", typ: &goType{Name: "Hit", SchemaRef: ir.RootKey("h")}, ref: ir.RootKey("h")},
		{name: "unregistered ref is ignored", ref: ir.RootKey("missing")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reg := newTypeRegistry(opensearchAPIPkgName)
			if tt.typ != nil {
				_, ok := reg.register(tt.typ)
				require.True(t, ok)
			}
			reg.addParamName(tt.ref, "refresh")
			reg.addParamName(tt.ref, "refresh")
			got, ok := reg.lookup(tt.ref)
			if tt.typ == nil {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			require.Equal(t, tt.wants, got.ParamNames)
		})
	}
}
