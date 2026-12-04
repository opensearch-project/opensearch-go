// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package main

import (
	"fmt"
	"go/token"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

// goTypeRawMessage is the Go type expression the walker returns when a schema
// cannot be resolved to a named type: an unresolvable $ref, an untyped or empty
// schema, or a generic type parameter. Callers test against it to decide whether a
// schema resolved to something typed, so it is a sentinel and not merely the name
// of a type -- keep the spelling in one place rather than comparing bare literals.
const goTypeRawMessage = "json.RawMessage"

type walker struct {
	registry *typeRegistry
	spec     *openapi3.T
	inFlight set[ir.SchemaKey] // cycle detection
	vrange   VersionRange

	// excludedFields collects properties dropped by the version-range
	// filter so the caller can render breadcrumb comments. Each entry is
	// keyed as "<TypeName>.<FieldName>" with a "(req)" or "(resp)" suffix
	// to disambiguate the same type appearing on both sides of a request.
	excludedFields []ir.Exclusion
	excSeen        map[string]bool // dedupe key: qualified field name

	// paramPass is set by the query-param enum pass. It widens enum detection to
	// every enumShape and registers a type of any shape other than
	// enumShapeConst as a string alias, so a param typed with one stays
	// assignable from and to plain string and []string. A strict-const param
	// type stays a defined type (see resolveStringEnumConst).
	paramPass bool

	// warnOut receives generator diagnostics. Nil discards them, which keeps
	// tests quiet unless they assert on the output.
	warnOut io.Writer
}

// walkSchema resolves a SchemaRef and returns the Go type expression.
// For named schemas it registers a goType; for inline schemas it returns
// a primitive or composite type string.
func (w *walker) walkSchema(ref *openapi3.SchemaRef, schemaKey ir.SchemaKey, group string, isRespBody bool) string {
	if ref == nil {
		return goTypeRawMessage
	}

	if ref.Ref != "" {
		return w.walkRef(ref, schemaKey, group, isRespBody)
	}

	// Inline schema.
	if ref.Value == nil {
		return goTypeRawMessage
	}
	return w.resolveInlineSchema(ref.Value, schemaKey, group, isRespBody)
}

// walkRef resolves a $ref schema, including alias/cycle detection and the
// special-case for parent-scoped oneOf/anyOf unions.
func (w *walker) walkRef(ref *openapi3.SchemaRef, schemaKey ir.SchemaKey, group string, isRespBody bool) string {
	name := refSchemaName(ref.Ref)
	if goType, ok := isScalarAlias(name); ok {
		return goType
	}
	key := ir.RootKey(name)
	if existing, ok := w.registry.lookup(key); ok {
		return existing.Name
	}
	if w.inFlight.has(key) {
		return schemaTypeName(key, false)
	}

	if enumName, ok := w.resolveStringEnumConst(key, ref.Value, group, false); ok {
		return enumName
	}

	if resolved, ok := w.resolveRefUnion(ref, schemaKey, group); ok {
		return resolved
	}

	return w.resolveNamedSchema(key, ref.Value, group, isRespBody)
}

// resolveRefUnion handles the case where a $ref points to a pure oneOf/anyOf
// schema (no properties). Such a schema would otherwise be routed to
// resolveNamedSchema and registered as an empty struct (it has no properties to
// collect), so it is sent to resolveUnionType instead.
//
// The union is keyed by the REFERENCED schema's own canonical key
// (_common.analysis___Analyzer -> CommonAnalysisAnalyzer), not by the caller's
// field path. A $ref'd schema is a named schema with its own identity: keying it
// by whichever field happened to reference it produced names like
// IndicesIndexSettingsAnalysisAnalyzerValue for a schema the spec calls Analyzer,
// and discarded the identity that carries the schema's `discriminator`. Only a
// genuinely inline union is parent-scoped, which resolveInlineSchema handles.
//
// There is one exception, which the parent-scoped key still serves: if the
// referenced schema's own key derives a Go type name already held by a DIFFERENT
// schema, registering under it would be dropped by the registry's collision
// guard and the union would silently degrade to json.RawMessage. In that case it
// falls back to the caller's parent-scoped key -- unless that name would in turn
// equal the parent struct's own name, which would drop the PARENT instead (the
// tasks.list bug: see TestWalkerRefUnionNameCollision). Both operands of that
// parent-name check matter, because for non-_common keys the resp-body and
// non-resp-body name forms differ.
func (w *walker) resolveRefUnion(ref *openapi3.SchemaRef, schemaKey ir.SchemaKey, group string) (string, bool) {
	if ref.Value == nil || len(ref.Value.Properties) != 0 {
		return "", false
	}
	if len(ref.Value.OneOf) == 0 && len(ref.Value.AnyOf) == 0 {
		return "", false
	}
	if resolvedGoType := resolveOneOfGoType(ref.Value); resolvedGoType != "" {
		return resolvedGoType, true
	}

	unionKey := refKey(ref.Ref)
	if unionKey.IsZero() || w.nameTakenByOtherSchema(unionKey) {
		unionKey = w.parentScopedUnionKey(ref, schemaKey)
	}
	return w.resolveUnionType(ref.Value, unionKey, group), true
}

// nameTakenByOtherSchema reports whether the Go type name unionKey derives is
// already registered to a different schema ref. Registering under a taken name is
// dropped by the registry (see typeRegistry.register), which would degrade the
// union to json.RawMessage, so the caller keys it differently instead.
func (w *walker) nameTakenByOtherSchema(unionKey ir.SchemaKey) bool {
	existing, ok := w.registry.lookupByName(schemaTypeName(unionKey, false))
	return ok && existing.SchemaRef != unionKey
}

// parentScopedUnionKey returns the caller-field-scoped key for a union
// (<parentKey>.<field>), or the referenced schema's own key when the
// parent-scoped name would collide with the parent struct's own name.
//
// That collision is the case resolveRefUnion's doc comment calls out: the union
// registers first, the parent struct's name is then already taken, and the parent
// is silently dropped -- degrading the whole parent response to json.RawMessage.
//
// A root key has no parent to be scoped under and is returned as it is.
func (w *walker) parentScopedUnionKey(ref *openapi3.SchemaRef, schemaKey ir.SchemaKey) ir.SchemaKey {
	parentKey, ok := schemaKey.Parent()
	if !ok {
		return schemaKey
	}
	unionName := schemaTypeName(schemaKey, false)
	if unionName != schemaTypeName(parentKey, false) && unionName != schemaTypeName(parentKey, true) {
		return schemaKey
	}
	if k := refKey(ref.Ref); !k.IsZero() {
		return k
	}
	return schemaKey
}

func (w *walker) resolveNamedSchema(key ir.SchemaKey, schema *openapi3.Schema, group string, isRespBody bool) string {
	if schema != nil && extensionBool(schema.Extensions, extGenericTypeParam) {
		return goTypeRawMessage
	}

	if got, ok := w.resolvePropertylessSchema(schema, key, group, isRespBody); ok {
		return got
	}

	// An allOf that adds nothing to its base describes the same shape as the base:
	// resolve to it rather than emitting a wrapper that only embeds it.
	if got, ok := w.resolveCollapsedBase(schema, key, group, isRespBody); ok {
		return got
	}

	// A narrowed union whose branches declare no properties (Buckets narrowed to
	// keyed or listed QueryContainers) is the narrowing union itself: a struct merge
	// takes no field from it and keeps only the erased base. Branches that declare
	// properties (AggregationContainer) are a genuine composition and merge below.
	if schema != nil {
		if narrowed, ok := narrowedUnionMember(schema); ok && !w.branchesDeclareProperties(narrowed, make(set[string])) {
			return w.resolveInlineSchema(narrowed, key, group, isRespBody)
		}
	}

	name := schemaTypeName(key, isRespBody)
	shared := isSharedSchema(key)

	// Derive the owning group from the schema key itself, not the operation
	// that triggered the traversal. This prevents cross-package misrouting
	// when schema A references schema B from a different group.
	ownerGroup := group
	if g := key.Group(); g != "" {
		ownerGroup = g
	}

	t := &goType{
		Name:      name,
		Pkg:       typePkg(shared, ownerGroup, w.registry),
		SchemaRef: key,
		IsResp:    isRespBody,
		IsShared:  shared,
	}

	w.inFlight.add(key)
	defer delete(w.inFlight, key)

	if schema != nil {
		t.Fields = w.collectFields(schema, key, group, name, isRespBody)
		t.Comment = schema.Description
		t.ExtraKeys = w.extraKeysFor(schema, t.Fields, key, group)
	}

	return w.registry.registeredName(t)
}

func (w *walker) resolveInlineSchema(schema *openapi3.Schema, schemaKey ir.SchemaKey, group string, isRespBody bool) string {
	// allOf: flatten into a single struct, unless the merge is really a narrowed
	// union (see narrowedUnionMember), in which case the narrowing member is the
	// only informative one and a struct merge would discard it.
	if len(schema.AllOf) > 0 {
		if narrowed, ok := narrowedUnionMember(schema); ok {
			return w.resolveInlineSchema(narrowed, schemaKey, group, isRespBody)
		}
		return w.resolveAllOf(schema, schemaKey, group, isRespBody)
	}

	// oneOf/anyOf: use resolved type if all branches are the same primitive.
	if len(schema.OneOf) > 0 || len(schema.AnyOf) > 0 {
		if resolvedGoType := resolveOneOfGoType(schema); resolvedGoType != "" {
			return resolvedGoType
		}
		return w.resolveUnionType(schema, schemaKey, group)
	}

	if schema.Type == nil {
		if len(schema.Properties) > 0 {
			return w.resolveObjectSchema(schema, schemaKey, group, isRespBody)
		}
		return goTypeRawMessage
	}

	// Primitive types.
	if schema.Type.Is(openapi3.TypeString) {
		if name, ok := w.resolveStringEnum(schema, group); ok {
			return name
		}
		if name, ok := w.resolveOpaqueString(schema, group); ok {
			return name
		}
		return goStringType(schema)
	}
	if schema.Type.Is(openapi3.TypeInteger) {
		return goIntType(schema)
	}
	if schema.Type.Is(openapi3.TypeNumber) {
		return goNumberType(schema)
	}
	if schema.Type.Is(openapi3.TypeBoolean) {
		return "bool"
	}

	// Array.
	if schema.Type.Is(openapi3.TypeArray) {
		elemType := goTypeRawMessage
		if schema.Items != nil {
			elemType = w.walkSchema(schema.Items, schemaKey.Item(), group, false)
		}
		return "[]" + elemType
	}

	// Object.
	if schema.Type.Is(openapi3.TypeObject) {
		return w.resolveObjectSchema(schema, schemaKey, group, isRespBody)
	}

	// OpenAPI 3.1 nullable scalar, e.g. type: ["null", "string"]. The single-type
	// checks above miss it (Type.Is needs one element); resolve the lone non-null
	// primitive so the field is typed (*string etc.) rather than json.RawMessage.
	if gt := nullablePrimitiveGoType(schema); gt != "" {
		return gt
	}

	return goTypeRawMessage
}

func (w *walker) resolveObjectSchema(schema *openapi3.Schema, schemaKey ir.SchemaKey, group string, isRespBody bool) string {
	// map type: additionalProperties without named properties.
	if schema.AdditionalProperties.Schema != nil && len(schema.Properties) == 0 {
		valType := w.walkSchema(schema.AdditionalProperties.Schema, schemaKey.Value(), group, false)
		return "map[string]" + valType
	}

	// Named object with properties: register as a type.
	if len(schema.Properties) > 0 {
		name := schemaTypeName(schemaKey, isRespBody)
		shared := isSharedSchema(schemaKey)
		t := &goType{
			Name:      name,
			Pkg:       typePkg(shared, group, w.registry),
			SchemaRef: schemaKey,
			IsResp:    isRespBody,
			IsShared:  shared,
			Fields:    w.walkProperties(schema, schemaKey, group, name, isRespBody),
			Comment:   schema.Description,
		}
		t.ExtraKeys = w.extraKeysFor(schema, t.Fields, schemaKey, group)
		return w.registry.registeredName(t)
	}

	// Empty object or additionalProperties: true.
	if schema.AdditionalProperties.Has != nil && *schema.AdditionalProperties.Has {
		return "map[string]json.RawMessage"
	}

	return goTypeRawMessage
}

func (w *walker) resolveAllOf(schema *openapi3.Schema, schemaKey ir.SchemaKey, group string, isRespBody bool) string {
	// An allOf that adds nothing to its base describes the same shape as the base:
	// resolve to it rather than emitting a wrapper that only embeds it.
	if got, ok := w.resolveCollapsedBase(schema, schemaKey, group, isRespBody); ok {
		return got
	}

	name := schemaTypeName(schemaKey, isRespBody)
	shared := isSharedSchema(schemaKey)

	t := &goType{
		Name:      name,
		Pkg:       typePkg(shared, group, w.registry),
		SchemaRef: schemaKey,
		IsResp:    isRespBody,
		IsShared:  shared,
		Comment:   schema.Description,
	}

	w.inFlight.add(schemaKey)
	defer delete(w.inFlight, schemaKey)

	seen := make(map[string]string)
	redundant := w.redundantOverrideTags(schema)
	for _, sub := range schema.AllOf {
		if sub.Ref != "" {
			goTypeName := w.walkSchema(sub, schemaKey, group, false)
			if goTypeName != goTypeRawMessage {
				t.Fields = append(t.Fields, goField{
					GoType:  goTypeName,
					IsEmbed: true,
				})
				continue
			}
		}
		var subSchema *openapi3.Schema
		if sub.Value != nil {
			subSchema = sub.Value
		}
		if subSchema == nil {
			continue
		}
		for _, f := range w.allOfMemberFields(subSchema, schemaKey, group, name, isRespBody) {
			if redundant[f.JSONName] {
				continue
			}
			t.Fields = appendMergedField(t.Fields, seen, f, schemaKey)
		}
	}

	t.ExtraKeys = w.extraKeysFor(schema, t.Fields, schemaKey, group)

	return w.registry.registeredName(t)
}

// fieldKeyedSchemas lists the spec schemas that get a Fields map for their
// open keys. A listed schema decodes its field-keyed values, so a schema is
// listed only once its value types match what the server accepts: a non-union
// value that does not match fails the whole decode, and a union value that does
// not match is kept as raw JSON.
//
//nolint:gochecknoglobals // const-ish read-only lookup table
var fieldKeyedSchemas = set[ir.SchemaKey]{
	ir.RootKey("_common.query_dsl___TermsQuery"): {},
}

// extraKeysFor returns the open-keyed map a struct needs beside its fixed fields.
// Two schemas qualify. One is an allowlisted schema (fieldKeyedSchemas) that
// declares propertyNames and additionalProperties, on the schema or one of its
// inline allOf members; without propertyNames, additionalProperties stays
// undeclared. The other is a schema whose additionalProperties or
// unevaluatedProperties references aggregateSchemaRef (see aggregateExtraKeys),
// which needs neither the allowlist nor propertyNames. A schema with no fixed
// fields is a plain map type and gets neither.
func (w *walker) extraKeysFor(schema *openapi3.Schema, fields []goField, key ir.SchemaKey, group string) *extraKeys {
	if len(fields) == 0 {
		return nil
	}
	if x := w.aggregateExtraKeys(schema, fields); x != nil {
		return x
	}
	if !fieldKeyedSchemas.has(key) {
		return nil
	}
	candidates := []*openapi3.Schema{schema}
	for _, sub := range schema.AllOf {
		if sub.Ref == "" && sub.Value != nil {
			candidates = append(candidates, sub.Value)
		}
	}
	for _, c := range candidates {
		if c.PropertyNames == nil || c.PropertyNames.Value == nil || c.AdditionalProperties.Schema == nil {
			continue
		}
		taken := make(set[string])
		for _, f := range fields {
			if !f.IsEmbed {
				taken.add(f.GoName)
			}
		}
		goName := "Fields"
		if taken.has(goName) {
			goName = "ExtraFields"
		}
		valueType := w.walkSchema(c.AdditionalProperties.Schema, key.Value(), group, false)
		vt, _ := w.registry.lookupByName(valueType)
		return &extraKeys{
			GoName:    goName,
			ValueType: valueType,
			Known:     w.knownKeys(fields),
			KeyTitle:  c.PropertyNames.Value.Title,
			RawValue:  vt != nil && vt.IsUnion,
		}
	}
	return nil
}

// aggregateSchemaRef is the $ref of the aggregation result union a bucket nests
// its sub-aggregations as.
const aggregateSchemaRef = "#/components/schemas/_common.aggregations___Aggregate"

// aggregateExtraKeys returns the Aggregations map for a schema whose free-form
// properties (additionalProperties, or unevaluatedProperties beside an allOf) are
// aggregation results: a bucket keys its sub-aggregations by their request name.
// The Aggregate ref is not walked here: it is a union that reaches back into the
// bucket types still being built, and walking it would stop their allOf wrappers
// collapsing. Its Go name is derived instead; the union is a union of raw JSON, so
// a value it cannot decode stays raw.
func (w *walker) aggregateExtraKeys(schema *openapi3.Schema, fields []goField) *extraKeys {
	isAgg := func(r *openapi3.SchemaRef) bool { return r != nil && r.Ref == aggregateSchemaRef }
	if !isAgg(schema.AdditionalProperties.Schema) && !isAgg(schema.UnevaluatedProperties.Schema) {
		return nil
	}
	return &extraKeys{
		GoName:    "Aggregations",
		ValueType: schemaTypeName(refKey(aggregateSchemaRef), false),
		Known:     w.knownKeys(fields),
		KeyTitle:  "aggregation",
		RawValue:  true,
	}
}

// knownKeys returns the sorted JSON keys of fields, descending into embedded types.
func (w *walker) knownKeys(fields []goField) []string {
	keys := make(set[string])
	var collect func(fs []goField)
	collect = func(fs []goField) {
		for _, f := range fs {
			if !f.IsEmbed {
				keys.add(f.JSONName)
				continue
			}
			if emb, ok := w.registry.lookupByName(f.GoType); ok {
				collect(emb.Fields)
			}
		}
	}
	collect(fields)
	return slices.Sorted(maps.Keys(keys))
}

// walkProperties iterates the properties of a schema and returns the
// corresponding goField slice. parentTypeName and isRespBody are used to
// qualify version-filter exclusions for breadcrumb rendering.
func (w *walker) walkProperties(schema *openapi3.Schema, parentKey ir.SchemaKey, group, parentTypeName string, isRespBody bool) []goField {
	if len(schema.Properties) == 0 {
		return nil
	}

	required := make(map[string]bool, len(schema.Required))
	for _, r := range schema.Required {
		required[r] = true
	}

	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	sort.Strings(names)

	// Pre-compute Go names and resolve collisions. baseGoName strips leading
	// underscores, so a JSON field like "_score" produces the same Go name as a
	// sibling "score" (both legitimately exist in a server response: e.g.
	// CompletionSuggestOption has _score from SearchHit inlining and score from
	// the suggestion itself). A property without a leading underscore claims the
	// bare Go name; each underscore-prefixed sibling yields and takes a "Raw"
	// suffix, bumped ("Raw", "Raw2", ...) until unique so three-plus colliding
	// properties each get a distinct field.
	goNames := make(map[string]string, len(names))
	for _, name := range names {
		goNames[name] = baseGoName(name)
	}
	taken := make(set[string], len(names))
	assign := func(name string) {
		base := goNames[name]
		candidate := base
		for suffix := 0; ; suffix++ {
			if !taken.has(candidate) {
				break
			}
			candidate = base + "Raw"
			if suffix > 0 {
				candidate += strconv.Itoa(suffix + 1)
			}
		}
		taken.add(candidate)
		goNames[name] = candidate
	}
	// Non-underscore properties claim the bare name first; underscore-prefixed
	// properties disambiguate after. names is already sorted, so both passes are
	// deterministic and output is stable.
	for _, name := range names {
		if !strings.HasPrefix(name, "_") {
			assign(name)
		}
	}
	for _, name := range names {
		if strings.HasPrefix(name, "_") {
			assign(name)
		}
	}

	fields := make([]goField, 0, len(schema.Properties))
	for _, name := range names {
		propRef := schema.Properties[name]
		childKey := parentKey.Property(name)
		goType := w.walkSchema(propRef, childKey, group, false)

		isRequired := required[name]
		nullable := isNullableSchema(propRef)
		isPointer := (!isRequired || nullable) && !isCollectionType(goType)
		// Presence and nullability are orthogonal in OpenAPI: `required` says
		// whether the key must appear, a null branch says whether its value may
		// be null. An optional nullable field (DateRangeQuery.from, for one) may
		// be absent, so it gets omitempty like any other optional field, and a
		// nil pointer means "omit" rather than "send null". Only a required
		// nullable field keeps the bare tag, so nil marshals as the explicit
		// null the schema demands.
		omitEmpty := !isRequired

		// json.RawMessage already encodes absent as nil, so a pointer wrapper is
		// redundant. omitempty stays spec-driven: RawMessage is a []byte, so an
		// absent (nil, len 0) field is dropped while an explicit
		// json.RawMessage("null") has len 4 and is still emitted as null.
		// Forcing omitempty off is what loses that distinction - it collapses
		// absent and null into the same wire `null`, which OpenSearch rejects
		// for object-typed fields (ValueType.OBJECT accepts START_OBJECT only).
		if goType == goTypeRawMessage {
			isPointer = false
		}

		if isPointer {
			goType = "*" + goType
		}

		var comment, versionAdded, versionDeprecated, deprecMsg string
		if propRef != nil && propRef.Value != nil {
			comment = propRef.Value.Description
		}
		versionAdded = refExtensionString(propRef, extVersionAdded)
		versionDeprecated = refExtensionString(propRef, extVersionDeprecated)
		deprecMsg = refExtensionString(propRef, extDeprecationMessage)

		vRemoved := refExtensionString(propRef, extVersionRemoved)
		if !w.vrange.Includes(versionAdded, vRemoved, versionDeprecated) { //nolint:nestif // version-filter branching is intentional
			side := "(resp)"
			if !isRespBody {
				side = "(req)"
			}
			qualified := parentTypeName + "." + name + " " + side
			if !w.excSeen[qualified] {
				if w.excSeen == nil {
					w.excSeen = make(map[string]bool)
				}
				w.excSeen[qualified] = true
				if exc := w.vrange.Exclusion(qualified, versionAdded, vRemoved, versionDeprecated); exc != nil {
					w.excludedFields = append(w.excludedFields, ir.Exclusion{
						Name:    exc.Name,
						Reason:  exc.Reason,
						IsOlder: exc.IsOlder,
					})
				}
			}
			continue
		}

		fields = append(fields, goField{
			GoName:            goNames[name],
			JSONName:          name,
			GoType:            goType,
			IsPointer:         isPointer,
			OmitEmpty:         omitEmpty,
			Comment:           comment,
			VersionAdded:      versionAdded,
			VersionDeprecated: versionDeprecated,
			DeprecationMsg:    deprecMsg,
		})
	}

	return fields
}

// refSchemaName extracts the component schema name from a $ref string.
// e.g. "#/components/schemas/_common___ShardStatistics" -> "_common___ShardStatistics"
func refSchemaName(ref string) string {
	const prefix = "#/components/schemas/"
	if strings.HasPrefix(ref, prefix) {
		return ref[len(prefix):]
	}
	return ""
}

// refKey returns the root key of the component schema a $ref string names, or
// the zero key for a ref that names none.
func refKey(ref string) ir.SchemaKey {
	return ir.RootKey(refSchemaName(ref))
}

// resolveSchemaAlias follows a chain of bare-$ref alias component schemas to the
// terminal (non-alias) schema key. A bare alias is a component declared as
// `Foo: {$ref: Bar}`; kin-openapi sets such a component's SchemaRef.Ref to the
// target while still resolving .Value. The walker registers the terminal type
// under its own key, so an operation whose ResponseRef is an alias key would
// miss registry.lookup and degrade the whole response to raw json.RawMessage.
// Resolving to the terminal key lets the lookup find the registered struct.
//
// Returns key unchanged if it is not an alias, is unknown, or the chain cycles.
func resolveSchemaAlias(key string, spec *openapi3.T) string {
	if spec == nil || spec.Components == nil || spec.Components.Schemas == nil {
		return key
	}
	seen := make(set[string])
	for {
		if seen.has(key) {
			return key
		}
		seen.add(key)
		sr, ok := spec.Components.Schemas[key]
		if !ok || sr.Ref == "" {
			return key
		}
		next := refSchemaName(sr.Ref)
		if next == "" {
			return key
		}
		key = next
	}
}

// isSharedSchema returns true if the schema key belongs to a shared namespace
// (_common___, _common.X___, or group._common___) that should be emitted to
// types_gen.go. The namespace is the group of the key's root.
func isSharedSchema(key ir.SchemaKey) bool {
	group := key.Group()
	if group == "" {
		return false
	}

	return strings.HasPrefix(group, "_common") || strings.HasSuffix(group, "._common")
}

// isCollectionType returns true if the Go type is a slice or map (should
// not get pointer treatment since nil is their zero value).
func isCollectionType(goType string) bool {
	return strings.HasPrefix(goType, "[]") || strings.HasPrefix(goType, "map[")
}

// resolveStringEnum handles a string schema that opts into typed-enum
// generation via the x-enum-name extension. When the marker is present and the
// schema carries a non-empty enum: constraint, it registers a shared
// int-backed iota enum type (named by the marker) and returns its Go name. The
// type is registered once and reused across every field that references it
// (e.g. security status across all security responses). Returns ("", false)
// when the schema does not opt in, so the caller falls back to a plain string.
func (w *walker) resolveStringEnum(schema *openapi3.Schema, group string) (string, bool) {
	name := extensionString(schema.Extensions, extEnumName)
	if name == "" {
		return "", false
	}
	if !token.IsIdentifier(name) {
		panic(fmt.Sprintf("resolveStringEnum: %s value %q is not a valid Go identifier", extEnumName, name))
	}
	values := enumStringValues(schema.Enum)
	if len(values) == 0 {
		return "", false
	}

	// Key the enum by its Go name under _common so it is shared (emitted once
	// in types_gen.go) and deduplicated across all referencing fields.
	key := ir.RootKey("_common___" + name)
	if existing, ok := w.registry.lookup(key); ok {
		// Two schemas sharing an x-enum-name must declare the same value set;
		// otherwise the second field would silently adopt the first enum's
		// values, yielding a closed-set type that rejects values it should
		// accept. Fail loudly rather than merge.
		if !slices.Equal(existing.EnumValues, values) {
			panic(fmt.Sprintf("resolveStringEnum: %s %q declared with conflicting value sets %q and %q",
				extEnumName, name, existing.EnumValues, values))
		}
		return existing.Name, true
	}

	t := &goType{
		Name:       name,
		Pkg:        typePkg(true, group, w.registry),
		SchemaRef:  key,
		IsShared:   true,
		IsEnum:     true,
		EnumValues: values,
		Comment:    schema.Description,
	}
	if registered, ok := w.registry.register(t); ok {
		return registered.Name, true
	}
	// Name collided with an existing type; fall back to plain string rather
	// than dropping to json.RawMessage.
	return "", false
}

// resolveOpaqueString handles a string schema without an enum that opts into an
// opaque Go token type via the x-type-name extension. It registers the type
// once, shared, and returns its Go name, so every field referencing the schema
// uses the same type. Returns ("", false) when the schema does not opt in.
func (w *walker) resolveOpaqueString(schema *openapi3.Schema, group string) (string, bool) {
	name := extensionString(schema.Extensions, extTypeName)
	if name == "" {
		return "", false
	}
	if !token.IsIdentifier(name) {
		panic(fmt.Sprintf("resolveOpaqueString: %s value %q is not a valid Go identifier", extTypeName, name))
	}
	key := ir.RootKey("_common___" + name)
	if existing, ok := w.registry.lookup(key); ok {
		return existing.Name, true
	}
	t := &goType{
		Name:           name,
		Pkg:            typePkg(true, group, w.registry),
		SchemaRef:      key,
		IsShared:       true,
		IsOpaqueString: true,
		Comment:        schema.Description,
	}
	if registered, ok := w.registry.register(t); ok {
		return registered.Name, true
	}
	return "", false
}

// resolveStringEnumConst registers a shared, string-backed enum type named after
// the schema key and returns its Go name. Outside the query-param pass it
// accepts only enumShapeConst and registers a defined string type. In the
// query-param pass (walker.paramPass) it accepts every shape enumParser.paramEnum
// does, and registers a string alias for any shape other than enumShapeConst, so
// the param stays assignable from and to plain string; enumShapeIntOrConst also
// gets a Count constructor (HasCount). forceAlias registers an alias even for
// enumShapeConst, for list-param elements that must accept a plain []string.
// Returns ("", false) when the schema is not an accepted enum (or is denied /
// version-filtered to nothing), so the caller falls back to its normal handling.
//
// The generated type is PERMISSIVE: backed by string, it round-trips unknown
// values (a newer server's role, a not-yet-listed value) rather than erroring.
// Its consts give discoverability; only defined (non-alias) types also give
// compile-time typo/drift detection, since an alias accepts any string. This
// differs from resolveStringEnum's closed int-backed enum, which rejects
// unknown wire values.
func (w *walker) resolveStringEnumConst(key ir.SchemaKey, schema *openapi3.Schema, group string, forceAlias bool) (string, bool) {
	name := schemaTypeName(key, false)
	p := enumParser{vr: w.vrange, deny: stringEnumDenyList, warnW: os.Stderr}
	parse := p.constOneOf
	if w.paramPass {
		parse = p.paramEnum
	}
	members, shape := parse(name, key, schema)
	if shape == enumShapeNone {
		return "", false
	}

	if existing, exists := w.registry.lookup(key); exists {
		return existing.Name, true
	}

	defaultValue, _ := schema.Default.(string)
	t := &goType{
		Name:         name,
		Pkg:          typePkg(true, group, w.registry),
		SchemaRef:    key,
		Default:      defaultValue,
		IsShared:     true,
		IsStringEnum: true,
		IsAlias:      w.paramPass && (forceAlias || shape != enumShapeConst),
		HasCount:     shape == enumShapeIntOrConst,
		EnumConsts:   members,
		Comment:      schema.Description,
	}
	if registered, registeredOK := w.registry.register(t); registeredOK {
		return registered.Name, true
	}
	// Name collided with an existing type; fall back to plain string rather than
	// dropping to json.RawMessage.
	return "", false
}

// enumStringValues converts a schema's enum constraint to a string slice,
// preserving declaration order and skipping any non-string entries.
func enumStringValues(enum []any) []string {
	values := make([]string, 0, len(enum))
	for _, e := range enum {
		if s, ok := e.(string); ok {
			values = append(values, s)
		}
	}
	return values
}

// goStringType returns the Go type for a string schema, considering format.
func goStringType(schema *openapi3.Schema) string {
	return "string"
}

// goIntType returns the Go type for an integer schema.
func goIntType(schema *openapi3.Schema) string {
	switch schema.Format {
	case "int64":
		return "int64"
	default:
		return "int"
	}
}

// goNumberType returns the Go type for a number schema.
func goNumberType(schema *openapi3.Schema) string {
	switch schema.Format {
	case "float":
		return "float32"
	default:
		return "float64"
	}
}

// primitiveGoType returns the Go primitive type for a schema that is a simple
// scalar (string, integer, number, boolean) with no composition. Returns ""
// if the schema is not a simple primitive.
func primitiveGoType(schema *openapi3.Schema) string {
	if schema.Type == nil {
		return ""
	}
	switch {
	case schema.Type.Is(openapi3.TypeString):
		return goStringType(schema)
	case schema.Type.Is(openapi3.TypeInteger):
		return goIntType(schema)
	case schema.Type.Is(openapi3.TypeNumber):
		return goNumberType(schema)
	case schema.Type.Is(openapi3.TypeBoolean):
		return "bool"
	}
	// OpenAPI 3.1 nullable form: a type array such as ["null", "string"].
	// Type.Is requires a single-element type set, so the cases above miss it;
	// resolve the lone non-null primitive (callers apply pointer/omitempty via
	// isNullableSchema). Returns "" for non-nullable multi-type unions, which
	// remain genuine unions / json.RawMessage.
	return nullablePrimitiveGoType(schema)
}

// nullablePrimitiveGoType handles the OpenAPI 3.1 nullable spelling where a
// scalar is declared as a two-element type set {"null", <primitive>} (e.g.
// `type: ["null", "string"]`). kin-openapi's Type.Is matches only single-element
// sets, so such fields would otherwise fall through to json.RawMessage. Returns
// the Go type for the single non-null primitive, or "" if the schema is not
// exactly null + one supported primitive (arrays/objects/multi-type unions are
// left to the union/object paths).
func nullablePrimitiveGoType(schema *openapi3.Schema) string {
	// Only the exact two-element set {"null", <primitive>} is resolved here.
	// Type sets with 3+ members (e.g. ["null","string","integer"]) are genuine
	// multi-type unions with no single Go primitive, so they intentionally
	// return "" and stay json.RawMessage.
	if schema.Type == nil || len(*schema.Type) != 2 || !schema.Type.Includes(openapi3.TypeNull) {
		return ""
	}
	switch {
	case schema.Type.Includes(openapi3.TypeString):
		return goStringType(schema)
	case schema.Type.Includes(openapi3.TypeInteger):
		return goIntType(schema)
	case schema.Type.Includes(openapi3.TypeNumber):
		return goNumberType(schema)
	case schema.Type.Includes(openapi3.TypeBoolean):
		return "bool"
	}
	return ""
}

// typePkg returns the full import path for a generated type based on whether
// it is shared (emitted to types_gen.go) or operation-specific.
func typePkg(shared bool, group string, reg *typeRegistry) string {
	if shared {
		return reg.CoreImport
	}
	return importPathForPkg(group, reg.CorePkg)
}

// resolveOneOfGoType examines a oneOf/anyOf schema and returns a Go primitive
// type if all non-null branches resolve to the same type. For example, a union
// of multiple string enums returns "string". A union of string and null returns
// "string" (the nullable branch is ignored since Go uses pointer/omitempty for
// optionality). Returns "" if the branches have incompatible types.
func resolveOneOfGoType(schema *openapi3.Schema) string {
	branches := schema.OneOf
	if len(branches) == 0 {
		branches = schema.AnyOf
	}
	if len(branches) == 0 {
		return ""
	}

	var resolvedGoType string
	for _, branch := range branches {
		if branch == nil {
			continue
		}

		// Follow $ref to get the actual schema value.
		s := branch.Value
		if s == nil {
			return ""
		}

		// Skip null branches (nullable unions).
		if s.Type != nil && s.Type.Is(openapi3.TypeNull) {
			continue
		}

		goType := primitiveGoType(s)
		if goType == "" {
			return ""
		}
		if resolvedGoType == "" {
			resolvedGoType = goType
		} else if resolvedGoType != goType {
			return ""
		}
	}
	return resolvedGoType
}

// isNullableSchema returns true if the schema is a oneOf/anyOf that includes
// a "null" type branch, or uses the OpenAPI 3.1 multi-type syntax with "null",
// indicating the value may be null. Whether the key must be present is a
// separate question answered by the parent schema's `required` list.
func isNullableSchema(ref *openapi3.SchemaRef) bool {
	if ref == nil || ref.Value == nil {
		return false
	}
	s := ref.Value
	if s.Type != nil && s.Type.Includes(openapi3.TypeNull) {
		return true
	}
	branches := s.OneOf
	if len(branches) == 0 {
		branches = s.AnyOf
	}
	for _, b := range branches {
		if b != nil && b.Value != nil && b.Value.Type != nil && b.Value.Type.Includes(openapi3.TypeNull) {
			return true
		}
	}
	return false
}

// collectFields gathers struct fields for a named schema. For pure-allOf
// schemas (allOf without local properties) it merges each sub-schema by
// embedding $refs and inlining inline properties. Otherwise it walks
// properties directly. parentTypeName and isRespBody are forwarded to
// walkProperties for breadcrumb qualification.
func (w *walker) collectFields(schema *openapi3.Schema, key ir.SchemaKey, group, parentTypeName string, isRespBody bool) []goField {
	if len(schema.AllOf) == 0 || len(schema.Properties) != 0 {
		return w.walkProperties(schema, key, group, parentTypeName, isRespBody)
	}

	var fields []goField
	seen := make(map[string]string)
	redundant := w.redundantOverrideTags(schema)
	for _, sub := range schema.AllOf {
		if sub.Ref != "" {
			if goTypeName := w.walkSchema(sub, key, group, false); goTypeName != goTypeRawMessage {
				fields = append(fields, goField{GoType: goTypeName, IsEmbed: true})
				continue
			}
		}
		if sub.Value == nil {
			continue
		}
		for _, f := range w.allOfMemberFields(sub.Value, key, group, parentTypeName, isRespBody) {
			if redundant[f.JSONName] {
				continue
			}
			fields = appendMergedField(fields, seen, f, key)
		}
	}
	return fields
}

// appendMergedField appends f to fields unless an earlier allOf member, or an
// earlier union branch, already declared its JSON name. seen maps each JSON name
// to the Go type it was first declared with. Two declarations must agree on the
// type, pointer aside: the struct holds one field per name, and keeping the first
// would silently drop the other's shape.
func appendMergedField(fields []goField, seen map[string]string, f goField, key ir.SchemaKey) []goField {
	prev, ok := seen[f.JSONName]
	if !ok {
		seen[f.JSONName] = f.GoType
		return append(fields, f)
	}
	if strings.TrimPrefix(prev, "*") != strings.TrimPrefix(f.GoType, "*") {
		panic(fmt.Sprintf("appendMergedField: %s: allOf members declare %q as both %q and %q", key, f.JSONName, prev, f.GoType))
	}
	return fields
}

// allOfMemberFields returns the fields an inline allOf member contributes to the
// merged struct: its own properties, then the properties of every branch when the
// member is a oneOf/anyOf.
//
// A union member carries no properties of its own; its fields live in the
// branches. The spec models AggregationContainer this way, as allOf [$ref
// Aggregation, {oneOf: [AdjacencyMatrixAggregation, ...]}]. Only one branch is
// present on the wire, so a field required within its branch is still optional
// on the merged struct.
func (w *walker) allOfMemberFields(member *openapi3.Schema, key ir.SchemaKey, group, parentTypeName string, isRespBody bool) []goField {
	fields := w.walkProperties(member, key, group, parentTypeName, isRespBody)
	for _, branch := range unionBranches(member) {
		for _, f := range w.branchFields(branch, key, group, parentTypeName, isRespBody, make(set[string])) {
			fields = append(fields, optionalField(f))
		}
	}
	return fields
}

// branchFields returns the properties a union branch declares: those along its
// allOf chain (see walkAllOfChain), and those of every branch of a union nested
// anywhere in that chain. Properties reached through a $ref are walked under that
// schema's own key, so inline types nested in them resolve to the same registered
// types as when the referenced schema is walked directly. visited is
// walkAllOfChain's.
func (w *walker) branchFields(
	ref *openapi3.SchemaRef, key ir.SchemaKey, group, parentTypeName string, isRespBody bool, visited set[string],
) []goField {
	var fields []goField
	w.walkAllOfChain(ref, key, visited, func(key ir.SchemaKey, s *openapi3.Schema) bool {
		fields = append(fields, w.walkProperties(s, key, group, parentTypeName, isRespBody)...)
		for _, branch := range unionBranches(s) {
			fields = append(fields, w.branchFields(branch, key, group, parentTypeName, isRespBody, visited)...)
		}
		return false
	})
	return fields
}

// branchesDeclareProperties reports whether any branch of union s declares a
// property along the walk branchFields takes, which is whether merging s into a
// struct contributes a field.
func (w *walker) branchesDeclareProperties(s *openapi3.Schema, visited set[string]) bool {
	for _, branch := range unionBranches(s) {
		declares := w.walkAllOfChain(branch, ir.SchemaKey{}, visited, func(_ ir.SchemaKey, b *openapi3.Schema) bool {
			return len(b.Properties) > 0 || w.branchesDeclareProperties(b, visited)
		})
		if declares {
			return true
		}
	}
	return false
}

// unionBranches returns the oneOf and anyOf branches of s.
func unionBranches(s *openapi3.Schema) openapi3.SchemaRefs {
	return slices.Concat(s.OneOf, s.AnyOf)
}

// optionalField returns f as an optional field: omitted when empty, and behind a
// pointer unless its zero value already means absent (collections, RawMessage).
func optionalField(f goField) goField {
	f.OmitEmpty = true
	if !f.IsPointer && f.GoType != goTypeRawMessage && !isCollectionType(f.GoType) {
		f.IsPointer = true
		f.GoType = "*" + f.GoType
	}
	return f
}

// resolvePropertylessSchema returns a Go type expression for schemas that
// have no explicit properties: primitives, arrays, and additional-properties
// maps. Response bodies and allOf-merged schemas fall through (return false).
func (w *walker) resolvePropertylessSchema(schema *openapi3.Schema, key ir.SchemaKey, group string, isRespBody bool) (string, bool) {
	if schema == nil || len(schema.Properties) != 0 {
		return "", false
	}
	if len(schema.AllOf) != 0 || isRespBody {
		return "", false
	}
	// A string schema carrying x-enum-name or x-type-name opts into a named
	// type even when it arrives here via a component $ref (resolveInlineSchema's
	// inline-string branch is bypassed for $ref'd schemas). Check before the
	// plain-primitive fallback so the marker is honored on either path.
	if schema.Type != nil && schema.Type.Is(openapi3.TypeString) {
		if name, ok := w.resolveStringEnum(schema, group); ok {
			return name, true
		}
		if name, ok := w.resolveOpaqueString(schema, group); ok {
			return name, true
		}
	}
	if goType := primitiveGoType(schema); goType != "" {
		return goType, true
	}
	if schema.Type != nil && schema.Type.Is(openapi3.TypeArray) {
		elemType := goTypeRawMessage
		if schema.Items != nil {
			elemType = w.walkSchema(schema.Items, key.Item(), group, false)
		}
		return "[]" + elemType, true
	}
	if schema.AdditionalProperties.Schema != nil {
		valType := w.walkSchema(schema.AdditionalProperties.Schema, key.Value(), group, false)
		return "map[string]" + valType, true
	}
	if schema.AdditionalProperties.Has != nil && *schema.AdditionalProperties.Has {
		return "map[string]json.RawMessage", true
	}
	return "", false
}
