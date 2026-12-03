// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package ir_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

// TestSchemaKeyString: a key renders as its joined form, which type names,
// override tables and diagnostics are derived from.
func TestSchemaKeyString(t *testing.T) {
	t.Parallel()

	root := ir.RootKey("cat.aliases___AliasesRecord")

	tests := []struct {
		name string
		key  ir.SchemaKey
		want string
	}{
		{name: "root", key: root, want: "cat.aliases___AliasesRecord"},
		{name: "property", key: root.Property("routing"), want: "cat.aliases___AliasesRecord.routing"},
		{name: "nested property", key: root.Property("routing").Property("index"), want: "cat.aliases___AliasesRecord.routing.index"},
		{name: "dotted property", key: root.Property("routing.index"), want: "cat.aliases___AliasesRecord.routing.index"},
		{name: "item", key: root.Property("aliases").Item(), want: "cat.aliases___AliasesRecord.aliasesItem"},
		{name: "value", key: root.Property("meta").Value(), want: "cat.aliases___AliasesRecord.metaValue"},
		{name: "branch", key: root.Branch("Object0"), want: "cat.aliases___AliasesRecord.Object0"},
		{name: "zero", key: ir.SchemaKey{}, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, tt.key.String())
		})
	}
}

// TestSchemaKeyEqual: keys built by the same steps from the same root are
// equal.
func TestSchemaKeyEqual(t *testing.T) {
	t.Parallel()

	root := ir.RootKey("_common___Foo")

	tests := []struct {
		name string
		a, b ir.SchemaKey
	}{
		{name: "same root", a: ir.RootKey("_common___Foo"), b: root},
		{name: "same path", a: root.Property("a").Item(), b: root.Property("a").Item()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.a, tt.b)
		})
	}
}

// TestSchemaKeyDistinct: keys built by different steps are distinct, including
// pairs whose joined forms are the same string.
func TestSchemaKeyDistinct(t *testing.T) {
	t.Parallel()

	root := ir.RootKey("_common___Foo")

	tests := []struct {
		name string
		a, b ir.SchemaKey
	}{
		{name: "a dotted property and a nested property", a: root.Property("routing.index"), b: root.Property("routing").Property("index")},
		{name: "a property named fooItem and the items of foo", a: root.Property("fooItem"), b: root.Property("foo").Item()},
		{name: "a property named fooValue and the values of foo", a: root.Property("fooValue"), b: root.Property("foo").Value()},
		{name: "a property and a union branch of one name", a: root.Property("Object0"), b: root.Branch("Object0")},
		{name: "a root and a property that render alike", a: ir.RootKey("_common___Foo.a"), b: root.Property("a")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.a.String(), tt.b.String(), "the case must render alike to test anything")
			require.NotEqual(t, tt.a, tt.b)
		})
	}
}

// TestSchemaKeyDifferentRoots: keys of different roots are distinct.
func TestSchemaKeyDifferentRoots(t *testing.T) {
	t.Parallel()

	require.NotEqual(t, ir.RootKey("_common___Foo"), ir.RootKey("_common___Bar"))
}

// TestSchemaKeyConcurrentIntern: keys built for one path on many goroutines at
// once are all equal, since every caller shares the one intern table.
func TestSchemaKeyConcurrentIntern(t *testing.T) {
	t.Parallel()

	const workers = 32

	keys := make([]ir.SchemaKey, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			keys[i] = ir.RootKey("_common___Concurrent").Property("a").Item().Property("b")
		})
	}
	wg.Wait()

	for _, k := range keys[1:] {
		require.Equal(t, keys[0], k)
	}
}

// TestSchemaKeyParts: a key reports its root, its parent and the step that
// made it, which callers read instead of parsing the joined form.
func TestSchemaKeyParts(t *testing.T) {
	t.Parallel()

	root := ir.RootKey("_common.analysis___Analyzer")
	prop := root.Property("filter.type")

	tests := []struct {
		name       string
		key        ir.SchemaKey
		wantRoot   ir.SchemaKey
		wantParent ir.SchemaKey
		wantStep   ir.KeyStep
		wantName   string
		wantGroup  string
		wantLocal  string
	}{
		{
			name: "root", key: root, wantRoot: root, wantStep: ir.StepRoot,
			wantName: "_common.analysis___Analyzer", wantGroup: "_common.analysis", wantLocal: "Analyzer",
		},
		{
			name: "dotted property", key: prop, wantRoot: root, wantParent: root, wantStep: ir.StepProperty,
			wantName: "filter.type", wantGroup: "_common.analysis",
		},
		{
			name: "item of a property", key: prop.Item(), wantRoot: root, wantParent: prop, wantStep: ir.StepItem,
			wantGroup: "_common.analysis",
		},
		{name: "zero", key: ir.SchemaKey{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.wantRoot, tt.key.Root())
			parent, _ := tt.key.Parent()
			require.Equal(t, tt.wantParent, parent)
			require.Equal(t, tt.wantStep, tt.key.Step())
			require.Equal(t, tt.wantName, tt.key.Name())
			require.Equal(t, tt.wantGroup, tt.key.Group())
			require.Equal(t, tt.wantLocal, tt.key.Local())
		})
	}
}

// TestSchemaKeyIsZero: only the zero key is zero; a root of an empty name is
// not a valid key and is the zero key too.
func TestSchemaKeyIsZero(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		key  ir.SchemaKey
		want bool
	}{
		{name: "zero value", key: ir.SchemaKey{}, want: true},
		{name: "root of empty name", key: ir.RootKey(""), want: true},
		{name: "root", key: ir.RootKey("_common___Foo")},
		{name: "property", key: ir.RootKey("_common___Foo").Property("a")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, tt.key.IsZero())
		})
	}
}

// TestSchemaKeyNestedUnder: NestedUnder reports a key reached from another
// through a property or a union branch of it, which is what renaming a
// collapsed schema's descendants follows.
func TestSchemaKeyNestedUnder(t *testing.T) {
	t.Parallel()

	root := ir.RootKey("_core.search___SearchResult")

	tests := []struct {
		name   string
		key    ir.SchemaKey
		parent ir.SchemaKey
		want   bool
	}{
		{name: "property", key: root.Property("hits"), parent: root, want: true},
		{name: "union branch", key: root.Branch("Object0"), parent: root, want: true},
		{name: "nested property", key: root.Property("hits").Property("total"), parent: root, want: true},
		{name: "item of a property", key: root.Property("a").Item(), parent: root, want: true},
		{name: "property of an item of a property", key: root.Property("a").Item().Property("b"), parent: root, want: true},
		{name: "itself", key: root, parent: root},
		{name: "an item", key: root.Item(), parent: root},
		{name: "a property of an item", key: root.Item().Property("a"), parent: root},
		{name: "a value", key: root.Value(), parent: root},
		{name: "another root that shares a prefix", key: ir.RootKey("_core.search___SearchResultJSONValue"), parent: root},
		{name: "a root that renders as a property", key: ir.RootKey("_core.search___SearchResult.hits"), parent: root},
		{name: "the zero key", key: ir.SchemaKey{}, parent: root},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, tt.key.NestedUnder(tt.parent))
		})
	}
}
