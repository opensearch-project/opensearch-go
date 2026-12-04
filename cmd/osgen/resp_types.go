// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package main

import (
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

// goField represents a single struct field in a generated Go type.
type goField struct {
	GoName            string // exported field name (e.g. "ClusterName")
	JSONName          string // wire name for json tag (e.g. "cluster_name")
	GoType            string // Go type expression (e.g. "int", "*string", "[]ShardInfo")
	IsPointer         bool   // field uses pointer semantics (optional/version-gated)
	IsEmbed           bool   // field is an embedded type (no field name or json tag)
	OmitEmpty         bool   // json tag includes omitempty
	Comment           string // short doc comment (usually from spec description)
	VersionAdded      string // semver when this field was introduced
	VersionDeprecated string // semver when this field was deprecated
	DeprecationMsg    string // explains what to use instead
}

// unionBranch represents one branch of a oneOf/anyOf union.
type unionBranch struct {
	Name string // Go accessor/const suffix (e.g. "TotalHits", "Int64")
	// GoType is the Go type of the branch value (e.g. "SearchTotalHits", "int64").
	GoType string
	// SchemaKey is the branch's own $ref schema key, when it came from a $ref
	// (e.g. "_common.analysis___CharFilterDefinition"). Retained because the
	// key's local segment is the only unqualified name for the branch: the Go
	// type name carries the group prefix, which the enclosing union name already
	// supplies. The zero key for inline and primitive branches.
	SchemaKey ir.SchemaKey
	// TokenClass is the JSON token this branch decodes from. It separates
	// branches only when they land in different classes (see ir.TokenClass).
	TokenClass ir.TokenClass
	// Required lists required object properties, probed for presence by the
	// key-presence fallback.
	Required     []string
	IsRef        bool   // branch came from a $ref (needs registry walk)
	VersionAdded string // x-version-added from the spec (orders the try-each fallback)
	// Ordinal is the position in the spec oneOf/anyOf array; the source of truth
	// for order (Name must never be parsed for it).
	Ordinal int

	// DiscriminatorValue is the wire value of the union's discriminator property
	// that selects this branch, resolved from the spec's discriminator.mapping or
	// from the const/enum the branch pins the property to. Empty unless the union
	// declares a discriminator that resolved for every branch.
	DiscriminatorValue string

	// DiscriminatorField is the Go field name on this branch's type that carries
	// the discriminator property, when the branch declares it as a plain string
	// field. Resolved during the walk, where the registry is at hand. See
	// ir.DiscriminatorBranch.DiscriminatorField.
	DiscriminatorField string
}

// extraKeys describes the open-keyed map a struct carries beside its fixed
// fields, e.g. the field name of a terms query mapped to its values.
type extraKeys struct {
	GoName    string   // map field name
	ValueType string   // Go type of the map values
	Known     []string // JSON keys of the fixed fields, including embedded types'
	KeyTitle  string   // propertyNames title (e.g. "field")
	RawValue  bool     // the value type is a union (has RawJSON and SetRaw)
}

// goType represents a generated Go struct type or oneOf/anyOf union.
type goType struct {
	Name      string       // Go type name (e.g. "ClusterHealthResp", "ShardStatistics")
	Pkg       string       // full import path (see ir.DefaultCoreImportPath)
	SchemaRef ir.SchemaKey // the walk path of the schema this type was generated from
	Fields    []goField    // struct fields in declaration order
	IsResp    bool         // true for top-level response body types (gets Inspect method)
	IsShared  bool         // true for types emitted to types_gen.go (shared across operations)
	IsUnion   bool         // true for oneOf/anyOf union types
	// IsAmbiguousWire marks a union whose branches collide on JSON token class,
	// so the payload must be inspected to pick one.
	IsAmbiguousWire bool
	IsEnum          bool             // true for int-backed iota enum types (x-enum-name marker)
	IsStringEnum    bool             // true for string-backed enum types (see enumParser; permissive)
	IsAlias         bool             // true when a string enum is emitted as `type X = string` (query-param-only enums)
	HasCount        bool             // true when a string enum also emits a <Name>Count(int) constructor (int-or-keyword query params)
	IsOpaqueString  bool             // true for opaque string tokens (x-type-name marker)
	Branches        []unionBranch    // union branches (only populated when IsUnion)
	EnumValues      []string         // allowed wire values (int-backed path; also the conflict-check key)
	EnumConsts      []constEnumValue // per-member values + doc/version metadata (string-backed path)
	Comment         string           // type doc comment

	// ParamNames lists the query parameter wire names whose value type is this
	// string enum, sorted and deduplicated.
	ParamNames []string
	// Default is the schema's default wire value for a string enum, or "".
	Default string

	// ExtraKeys, when non-nil, adds a map field for the keys the spec leaves open
	// next to the fixed properties (propertyNames + additionalProperties, or an
	// Aggregate-valued additionalProperties/unevaluatedProperties).
	ExtraKeys *extraKeys

	// Discriminator carries the spec's OpenAPI `discriminator` when the union
	// declares one and every branch resolved to a unique value. Nil otherwise,
	// including for a partially-resolvable discriminator: see
	// discriminatorValues for why resolution is all-or-nothing.
	Discriminator *unionDiscriminator
}

// typeRegistry tracks generated types, deduplicates by schema ref, and
// provides stable iteration order.
type typeRegistry struct {
	byRef  map[ir.SchemaKey]*goType // schema key -> type (for dedup)
	byName map[string]*goType       // Go name -> type (for collision detection)
	order  []ir.SchemaKey           // insertion-order schema keys

	// collisions records cases where two distinct schema refs derived the same
	// Go type name. The second registrant is dropped (see register), which
	// silently degrades the dropped type's output (e.g. a response struct
	// falling back to raw json.RawMessage). Surfaced by checkCollisions as a
	// stderr warning at generation time so the naming defect is fixed at the
	// source rather than hidden. Deduplicated by dropped ref (see register).
	collisions []nameCollision

	// CorePkg is the Go package name for the core API output (e.g. "opensearchapi").
	CorePkg string
	// CoreImport is the full import path for CorePkg.
	CoreImport string
}

// nameCollision records two schema refs that mapped to the same Go type name.
type nameCollision struct {
	Name       string       // the Go type name both refs produced
	KeptRef    ir.SchemaKey // schema key already holding the name
	DroppedRef ir.SchemaKey // schema key that was dropped because of the clash
}

func newTypeRegistry(corePkg string) *typeRegistry {
	coreImport := opensearchAPIImport
	if corePkg != opensearchAPIPkgName {
		coreImport = modulePath + "/" + corePkg
	}
	return &typeRegistry{
		byRef:      make(map[ir.SchemaKey]*goType),
		byName:     make(map[string]*goType),
		CorePkg:    corePkg,
		CoreImport: coreImport,
	}
}

// register adds a type to the registry. If the schema ref is already
// registered, it returns the existing type and false. If the Go name collides
// with a different schema ref, the new type is dropped, the collision is
// recorded once per dropped ref for later reporting, and (nil, false) is
// returned.
func (r *typeRegistry) register(t *goType) (*goType, bool) {
	if existing, ok := r.byRef[t.SchemaRef]; ok {
		return existing, false
	}
	if existing, ok := r.byName[t.Name]; ok {
		r.recordCollision(nameCollision{
			Name:       t.Name,
			KeptRef:    existing.SchemaRef,
			DroppedRef: t.SchemaRef,
		})
		return nil, false
	}
	r.byRef[t.SchemaRef] = t
	r.byName[t.Name] = t
	r.order = append(r.order, t.SchemaRef)
	return t, true
}

// registeredName registers t and returns the Go type name a reference to it
// should use: the registered type's name, or goTypeRawMessage when t's name is
// taken by another schema, so the reference never takes that schema's type.
func (r *typeRegistry) registeredName(t *goType) string {
	if registered, _ := r.register(t); registered != nil {
		return registered.Name
	}
	return goTypeRawMessage
}

// recordCollision appends c unless a collision for the same dropped ref is
// already recorded. A dropped ref can be re-attempted from multiple parent
// fields during the walk; deduping keeps the reported count equal to the number
// of distinct types actually lost.
func (r *typeRegistry) recordCollision(c nameCollision) {
	for _, existing := range r.collisions {
		if existing.DroppedRef == c.DroppedRef {
			return
		}
	}
	r.collisions = append(r.collisions, c)
}

// lookup returns a previously registered type by its schema ref.
func (r *typeRegistry) lookup(ref ir.SchemaKey) (*goType, bool) {
	t, ok := r.byRef[ref]
	return t, ok
}

// addParamName records wire as a query parameter using the string enum
// registered under ref, keeping ParamNames sorted and deduplicated.
func (r *typeRegistry) addParamName(ref ir.SchemaKey, wire string) {
	t, ok := r.byRef[ref]
	if !ok || !t.IsStringEnum {
		return
	}
	i, found := slices.BinarySearch(t.ParamNames, wire)
	if !found {
		t.ParamNames = slices.Insert(t.ParamNames, i, wire)
	}
}

// aliasRef points ref at an already-registered type instead of registering a new
// one, so a schema that is the same type as another resolves to it everywhere.
//
// Used for allOf schemas whose override contributes nothing beyond the base (see
// walker.collapsesToBase): the spec names them separately, but after erasing the
// generic type argument they describe the identical shape. Aliasing keeps every
// lookup path working -- notably the response-body classifier, which resolves an
// operation's Resp by its own ref and would otherwise degrade the response to raw
// JSON -- while emitting only one Go type.
//
// The alias is not appended to r.order, so the type is emitted once, under the
// name it was originally registered with.
func (r *typeRegistry) aliasRef(ref ir.SchemaKey, target *goType) {
	if ref.IsZero() || target == nil {
		return
	}
	if _, exists := r.byRef[ref]; exists {
		return
	}
	r.byRef[ref] = target
}

// rename changes a registered type's Go name, keeping the byName index in sync.
// Callers must rewrite references separately (see rewriteTypeRefs): type
// references are plain strings, not pointers to this entry.
func (r *typeRegistry) rename(t *goType, name string) {
	if t == nil || name == "" || name == t.Name {
		return
	}
	if _, taken := r.byName[name]; taken {
		return
	}
	delete(r.byName, t.Name)
	t.Name = name
	r.byName[name] = t
}

// lookupByName returns a previously registered type by its Go name.
func (r *typeRegistry) lookupByName(name string) (*goType, bool) {
	t, ok := r.byName[name]
	return t, ok
}

// checkCollisions reports cases where two distinct schema refs derived the same
// Go type name during registration. Such a collision silently drops the second
// type and degrades its output (e.g. a response struct downgraded to raw
// json.RawMessage). It writes a prominent warning to w for each collision and
// returns the number found (one per distinct dropped ref; see recordCollision),
// so the defect is visible at generation time rather than hidden. The fix
// belongs at the naming source (schemaTypeName or the key passed to register),
// not here.
//
// This is intentionally non-fatal: the spec currently contains several
// long-standing collisions in unrelated groups, and aborting generation would
// block all output until every one is resolved. Surfacing them loudly lets them
// be fixed incrementally.
func (r *typeRegistry) checkCollisions(w io.Writer) int {
	if len(r.collisions) == 0 {
		return 0
	}
	fmt.Fprintf(w, "WARNING: osgen detected %d Go type name collision(s) during type registration.\n", len(r.collisions))
	fmt.Fprintln(w, "Each collision silently drops a type and degrades its generated output")
	fmt.Fprintln(w, "(e.g. a typed response struct downgraded to raw json.RawMessage).")
	for _, c := range r.collisions {
		fmt.Fprintf(w, "  - name %q: kept schema %q, dropped schema %q\n", c.Name, c.KeptRef, c.DroppedRef)
	}
	fmt.Fprintln(w, "Fix the name derivation so the colliding refs map to distinct Go names.")
	return len(r.collisions)
}

// reportCollisions writes the registry's collision report to w and, if any were
// found, a trailing note that generation continued anyway. It is the non-fatal
// wrapper used by generateAPI: collisions are surfaced loudly but do not abort
// generation, since the spec has long-standing collisions in unrelated groups
// (see checkCollisions).
func reportCollisions(w io.Writer, r *typeRegistry) {
	if n := r.checkCollisions(w); n > 0 {
		fmt.Fprintf(w, "osgen: continuing despite %d type name collision(s); generated output for the dropped types is degraded\n", n)
	}
}

// all returns all registered types in insertion order.
func (r *typeRegistry) all() []*goType {
	result := make([]*goType, 0, len(r.order))
	for _, ref := range r.order {
		result = append(result, r.byRef[ref])
	}
	return result
}

// shared returns all shared types sorted by name for stable output.
func (r *typeRegistry) shared() []*goType {
	var result []*goType
	for _, ref := range r.order {
		t := r.byRef[ref]
		if t.IsShared {
			result = append(result, t)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// forOperation returns types associated with a specific operation (not shared).
func (r *typeRegistry) forOperation(group string) []*goType {
	var result []*goType
	for _, ref := range r.order {
		t := r.byRef[ref]
		if !t.IsShared && t.SchemaRef.Group() == group {
			result = append(result, t)
		}
	}
	return result
}

// reachableFrom returns all non-shared types transitively reachable from the
// given schema ref by following field type references and embeds.
//
// A response-body type (IsResp) is normally the operation's own Resp struct and
// is not duplicated as a sibling. But when another type references it as a field
// or branch -- e.g. a search hit's _source that $refs a get operation's response
// schema -- that schema is genuinely reachable structurally and must be emitted,
// or the field's type reference dangles. Such a type is only ever inlined into
// its own operation's Resp (its schema type is not otherwise emitted), so
// emitting it here as a referenced sibling is correct and non-duplicative.
func (r *typeRegistry) reachableFrom(startRef ir.SchemaKey) []*goType {
	visited := make(set[ir.SchemaKey])
	var result []*goType

	var walk func(ref ir.SchemaKey)
	walk = func(ref ir.SchemaKey) {
		t, ok := r.byRef[ref]
		if !ok {
			return
		}
		for _, f := range t.Fields {
			typeName := unwrapTypeName(f.GoType)
			child, ok := r.byName[typeName]
			if !ok || visited.has(child.SchemaRef) {
				continue
			}
			visited.add(child.SchemaRef)
			if !child.IsShared {
				result = append(result, child)
			}
			walk(child.SchemaRef)
		}
		for _, b := range t.Branches {
			typeName := unwrapTypeName(b.GoType)
			child, ok := r.byName[typeName]
			if !ok || visited.has(child.SchemaRef) {
				continue
			}
			visited.add(child.SchemaRef)
			if !child.IsShared {
				result = append(result, child)
			}
			walk(child.SchemaRef)
		}
	}

	walk(startRef)
	return result
}

// promoteSharedDeps walks all shared types and promotes any non-shared type
// they reference to shared. This ensures types used by shared types (e.g.
// SearchFieldCollapse used by InsightsSource) are emitted to types_gen.go.
func (r *typeRegistry) promoteSharedDeps() {
	changed := true
	for changed {
		changed = false
		for _, ref := range r.order {
			t := r.byRef[ref]
			if !t.IsShared {
				continue
			}
			for _, f := range t.Fields {
				typeName := unwrapTypeName(f.GoType)
				child, ok := r.byName[typeName]
				if !ok || child.IsShared || child.IsResp {
					continue
				}
				child.IsShared = true
				child.Pkg = t.Pkg
				changed = true
			}
			for _, b := range t.Branches {
				typeName := unwrapTypeName(b.GoType)
				child, ok := r.byName[typeName]
				if !ok || child.IsShared || child.IsResp {
					continue
				}
				child.IsShared = true
				child.Pkg = t.Pkg
				changed = true
			}
		}
	}
}
