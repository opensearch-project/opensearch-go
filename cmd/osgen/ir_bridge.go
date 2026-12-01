// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package main

import (
	"fmt"
	"go/token"
	"strings"

	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/emit"
	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/errwrap"
	"github.com/opensearch-project/opensearch-go/cmd/osgen/v5/ir"
)

// convertToIR translates the legacy apiOperation slice and typeRegistry into
// the new IR representation. This is the bridge between the existing extraction
// pipeline and the new emit phase.
func convertToIR(ops []apiOperation, reg *typeRegistry) *ir.Spec {
	spec := &ir.Spec{
		Registry: ir.NewTypeRegistry(reg.CorePkg, reg.CoreImport),
	}

	for i := range ops {
		spec.Operations = append(spec.Operations, convertOperation(&ops[i]))
	}

	for _, gt := range reg.all() {
		irType := convertType(gt)
		spec.Types = append(spec.Types, irType)
		spec.Registry.Register(irType)
	}

	classifyUnions(spec)

	return spec
}

func convertOperation(op *apiOperation) *ir.Operation {
	irOp := &ir.Operation{
		Group:             op.Group,
		TypePrefix:        op.TypePrefix,
		Description:       op.Description,
		VersionAdded:      op.VersionAdded,
		VersionDeprecated: op.VersionDeprecated,
		Deprecated:        op.Deprecated,
		DeprecationMsg:    op.DeprecationMsg,
		DocsURL:           op.DocsURL,
		ExcludedDistros:   op.ExcludedDistros,
		HTTPMethods:       op.HTTPMethods,
		PutOnlyPathFields: op.PutOnlyPathFields,
		PrimaryPath:       op.PrimaryPath,
		HasBody:           op.HasBody,
		IsNDJSON:          op.IsNDJSON,
		IsPointerReq:      op.IsPointerReq,
		IsNoBody:          op.IsNoBody,
		IsPlugin:          !coreGroups[groupPrefix(op.Group)],
		ResponseRef:       op.ResponseRef,
		ErrorWrappers:     resolveErrorWrappers(op),
		ErrorTypes:        op.ErrorTypes,
		Interceptor:       interceptors[op.Group],
		ResponseAllocator: respAllocs[op.Group],
	}

	// Plugin operations dispatch through their own flat client method; its
	// name shares the core acronym/idiomatic-abbreviation rules via
	// methodNameFromSuffix. Core operations carry names on DispatchRoutes.
	if irOp.IsPlugin {
		irOp.MethodName = methodNameFromSuffix(pluginGroupSuffix(op.Group))
	}

	// Build a set of required path param names from the path builder.
	requiredParams := make(map[string]bool, len(op.PathBuilder.Fields))
	for _, bf := range op.PathBuilder.Fields {
		if bf.Required {
			requiredParams[bf.Name] = true
		}
	}

	for _, f := range op.PathFields {
		irOp.PathFields = append(irOp.PathFields, ir.PathField{
			GoName:   f.GoName,
			WireName: f.WireName,
			IsList:   f.IsList,
			Required: requiredParams[f.GoName],
		})
	}

	for _, p := range op.QueryParams {
		irOp.QueryParams = append(irOp.QueryParams, convertQueryParam(p))
	}

	irOp.PathBuilder = convertPathBuilder(op.PathBuilder)

	for _, dr := range op.DispatchRoutes {
		fieldPath := ""
		if !dr.TopLevel {
			fieldPath = resolveFieldPath(dr.ReceiverType)
		}
		irOp.DispatchRoutes = append(irOp.DispatchRoutes, ir.DispatchRoute{
			ReceiverType: dr.ReceiverType,
			MethodName:   dr.MethodName,
			FieldPath:    fieldPath,
			TopLevel:     dr.TopLevel,
			Deprecated:   dr.Deprecated,
			Forward:      dr.Forward,
		})
	}

	// Convert sibling types.
	for _, st := range op.SiblingTypes {
		irOp.SiblingTypes = append(irOp.SiblingTypes, convertType(st))
	}

	// Convert response fields into a Type if present, or create an empty
	// response type for non-NoBody operations (the template always adds the
	// private response field).
	if !op.IsNoBody {
		respType := &ir.Type{
			Name:       op.TypePrefix + "Resp",
			SchemaRef:  op.ResponseRef,
			Kind:       ir.TypeStruct,
			Scope:      ir.ScopeResponse,
			OwnerGroup: op.Group,
		}
		for _, f := range op.RespFields {
			respType.Fields = append(respType.Fields, convertField(f))
		}
		irOp.Response = respType
	}

	// Response shape (map/array/raw) and element type.
	irOp.RespShape = op.RespShape
	if op.RespElemType != nil {
		irOp.RespElemType = convertType(op.RespElemType)
	}

	// Convert request body type.
	if op.HasTypedBody && len(op.ReqBodyFields) > 0 {
		name := op.ReqBodyTypeName
		if name == "" {
			name = op.TypePrefix + emit.BodySuffix
		}
		scope := ir.ScopeLocal
		if op.ReqBodyIsShared {
			scope = ir.ScopeShared
		}
		bodyType := &ir.Type{
			Name:       name,
			SchemaRef:  op.RequestRef,
			Kind:       ir.TypeStruct,
			Scope:      scope,
			OwnerGroup: op.Group,
		}
		for _, f := range op.ReqBodyFields {
			bodyType.Fields = append(bodyType.Fields, convertField(f))
		}
		irOp.RequestBody = bodyType
		irOp.HasTypedBody = true
	}

	for _, st := range op.ReqBodySiblings {
		irOp.ReqBodySiblings = append(irOp.ReqBodySiblings, convertType(st))
	}

	return irOp
}

func convertQueryParam(p apiQueryParam) ir.QueryParam {
	return ir.QueryParam{
		GoName:            p.GoName,
		WireName:          p.ParamName,
		Description:       p.Description,
		Default:           p.Default,
		GoType:            p.GoType,
		Kind:              classifyParamKind(p),
		Group:             sharedParamGroup(p.ParamName),
		Required:          p.Required,
		Deprecated:        p.Deprecated,
		IsStringEnum:      p.IsStringEnum,
		VersionAdded:      p.VersionAdded,
		VersionDeprecated: p.VersionDeprecated,
		DeprecationMsg:    p.DeprecationMsg,
	}
}

func classifyParamKind(p apiQueryParam) ir.ParamKind {
	switch {
	case p.IsDuration:
		return ir.ParamDuration
	case p.IsBool:
		return ir.ParamBool
	case p.IsInt:
		return ir.ParamInt
	case p.IsFloat:
		return ir.ParamFloat
	case p.IsList:
		return ir.ParamList
	default:
		return ir.ParamString
	}
}

func convertPathBuilder(b builder) ir.PathBuilder {
	pb := ir.PathBuilder{
		StructName: b.StructName,
	}
	for _, f := range b.Fields {
		pb.Fields = append(pb.Fields, ir.PathBuilderField{
			Name:     f.Name,
			Param:    f.Param,
			Required: f.Required,
			IsList:   f.IsList,
		})
	}
	for _, op := range b.Ops {
		conds := make([]ir.PathCaseCondition, 0, len(op.Conditions))
		for _, c := range op.Conditions {
			conds = append(conds, ir.PathCaseCondition{Field: c.Field, IsList: c.IsList})
		}
		pb.Ops = append(pb.Ops, ir.PathOp{
			Kind:       convertOpKind(op.Kind),
			Value:      op.Value,
			Conditions: conds,
		})
	}
	for _, dep := range b.PositionalDeps {
		pb.PositionalDeps = append(pb.PositionalDeps, ir.PathPositionalDep{
			Dependent: ir.PathBuilderField{
				Name:     dep.Dependent.Name,
				Param:    dep.Dependent.Param,
				Required: dep.Dependent.Required,
				IsList:   dep.Dependent.IsList,
			},
			Predecessor: ir.PathBuilderField{
				Name:     dep.Predecessor.Name,
				Param:    dep.Predecessor.Param,
				Required: dep.Predecessor.Required,
				IsList:   dep.Predecessor.IsList,
			},
		})
	}
	return pb
}

func convertOpKind(k opKind) ir.PathOpKind {
	switch k {
	case opLit:
		return ir.PathOpLit
	case opField:
		return ir.PathOpField
	case opList:
		return ir.PathOpList
	case opSwitch:
		return ir.PathOpSwitch
	case opCase:
		return ir.PathOpCase
	case opDefault:
		return ir.PathOpDefault
	case opSwitchEnd:
		return ir.PathOpSwitchEnd
	case opIf:
		return ir.PathOpIf
	case opIfEnd:
		return ir.PathOpIfEnd
	case opExplainCheck:
		return ir.PathOpExplainCheck
	default:
		return ir.PathOpLit
	}
}

func convertType(gt *goType) *ir.Type {
	t := &ir.Type{
		Name:      gt.Name,
		SchemaRef: gt.SchemaRef,
		Comment:   gt.Comment,
		Package:   gt.Pkg,
		IsAlias:   gt.IsAlias,
		HasCount:  gt.HasCount,

		ParamNames: gt.ParamNames,
		Default:    gt.Default,
	}

	switch {
	case gt.IsStringEnum:
		t.Kind = ir.TypeStringEnum
	case gt.IsOpaqueString:
		t.Kind = ir.TypeOpaqueString
	case gt.IsEnum:
		t.Kind = ir.TypeEnum
	case gt.IsUnion && gt.IsAmbiguousWire:
		t.Kind = ir.TypeAmbiguousWire
	case gt.IsUnion:
		t.Kind = ir.TypeUnion
	default:
		t.Kind = ir.TypeStruct
	}

	switch {
	case gt.IsShared:
		t.Scope = ir.ScopeShared
	case gt.IsResp:
		t.Scope = ir.ScopeResponse
	default:
		t.Scope = ir.ScopeLocal
	}

	for _, f := range gt.Fields {
		t.Fields = append(t.Fields, convertField(f))
	}

	for _, b := range gt.Branches {
		t.Branches = append(t.Branches, convertUnionBranch(b))
	}

	if gt.ExtraKeys != nil {
		t.ExtraKeys = &ir.ExtraKeys{
			GoName:    gt.ExtraKeys.GoName,
			ValueType: gt.ExtraKeys.ValueType,
			Known:     gt.ExtraKeys.Known,
			KeyTitle:  gt.ExtraKeys.KeyTitle,
			RawValue:  gt.ExtraKeys.RawValue,
		}
	}

	t.Discriminator = convertDiscriminator(gt)

	// The int-backed EnumFragment also emits a <Type>Unknown sentinel const in
	// the same scope; the string-backed StringEnumFragment emits no extra decls.
	// Reserve the sentinel only for the int path, so on the string path
	// FooUnknown (from a wire value literally "unknown") stays a valid, desirable
	// const rather than a reserved name.
	var reserved set[string]
	var consts []constEnumValue
	if gt.IsEnum {
		reserved = newSet(gt.Name + "Unknown")
		// The int path carries only wire values (no per-member doc/version data).
		consts = make([]constEnumValue, len(gt.EnumValues))
		for i, v := range gt.EnumValues {
			consts[i] = constEnumValue{Value: v}
		}
	} else {
		consts = gt.EnumConsts
	}
	t.EnumMembers = convertEnumMembers(gt.Name, consts, reserved)

	return t
}

// convertEnumMembers pairs each enum wire value with its generated Go const
// identifier (<TypeName><PascalValue>), reusing the shared acronym-aware
// segment titling so values like HTTP_VERSION_NOT_SUPPORTED render correctly.
// Each member carries its wire value plus the doc/version metadata from its
// constEnumValue (the int-backed path supplies value-only entries).
//
// reserved is the set of other identifiers the enum's fragment emits in the same
// declaration scope, which a member const must not collide with. The type name
// itself is always reserved; callers add fragment-specific names (the int-backed
// path adds its <Type>Unknown sentinel, the string-backed path adds nothing).
//
// It panics if a value yields an invalid Go identifier (e.g. an empty value, or
// one whose segments produce nothing) or if two distinct values collapse to the
// same const name (e.g. "FOO_BAR" and "FOO__BAR"), or onto a reserved name. All
// would otherwise emit uncompilable Go — failing loudly at generation time
// matches osgen's handling of other invalid-identifier cases (see naming.go).
// The string-enum path pre-validates and deduplicates its values in
// enumParser, so the identifier and dedup guards below never fire for it.
func convertEnumMembers(typeName string, consts []constEnumValue, reserved set[string]) []ir.EnumMember {
	if len(consts) == 0 {
		return nil
	}
	members := make([]ir.EnumMember, 0, len(consts))
	// Seed with the reserved names a member must not collide with: the type name
	// itself, plus any fragment-emitted decls the caller names. An empty or
	// otherwise-degenerate value could produce one of these and yield
	// uncompilable Go.
	seen := map[string]string{
		typeName: "<type name>",
	}
	for r := range sortedKeys(reserved) {
		seen[r] = "<reserved name>"
	}
	for _, cv := range consts {
		constName := typeName + enumValueIdent(cv.Value)
		if !token.IsIdentifier(constName) {
			panic(fmt.Sprintf("convertEnumMembers: enum value %q on type %q produced invalid Go const identifier %q",
				cv.Value, typeName, constName))
		}
		if prev, dup := seen[constName]; dup {
			panic(fmt.Sprintf("convertEnumMembers: enum values %q and %q on type %q both map to const %q",
				prev, cv.Value, typeName, constName))
		}
		seen[constName] = cv.Value
		members = append(members, ir.EnumMember{
			ConstName:         constName,
			Value:             cv.Value,
			Comment:           cv.Description,
			VersionAdded:      cv.VersionAdded,
			VersionDeprecated: cv.VersionDeprecated,
			DeprecationMsg:    cv.DeprecationMsg,
		})
	}
	return members
}

// enumValueIdent converts an enum wire value (typically SCREAMING_SNAKE_CASE)
// to a PascalCase identifier segment, expanding known acronyms (HTTP, URI, ...)
// via titleSegment. e.g. "NOT_FOUND" -> "NotFound", "HTTP_VERSION_NOT_SUPPORTED"
// -> "HTTPVersionNotSupported".
func enumValueIdent(value string) string {
	var sb strings.Builder
	for _, part := range strings.FieldsFunc(value, func(r rune) bool {
		return r == '_' || r == '.' || r == '-'
	}) {
		sb.WriteString(titleSegment(strings.ToLower(part)))
	}
	return sb.String()
}

func convertField(f goField) ir.Field {
	return ir.Field{
		GoName:            f.GoName,
		JSONName:          f.JSONName,
		GoType:            f.GoType,
		IsPointer:         f.IsPointer,
		IsEmbed:           f.IsEmbed,
		OmitEmpty:         f.OmitEmpty,
		Comment:           f.Comment,
		VersionAdded:      f.VersionAdded,
		VersionDeprecated: f.VersionDeprecated,
		DeprecationMsg:    f.DeprecationMsg,
	}
}

func convertUnionBranch(b unionBranch) ir.UnionBranch {
	return ir.UnionBranch{
		Name:         b.Name,
		GoType:       b.GoType,
		TokenClass:   b.TokenClass,
		Required:     b.Required,
		IsRef:        b.IsRef,
		VersionAdded: b.VersionAdded,
	}
}

// convertDiscriminator builds the emit-phase view of a union's OpenAPI
// discriminator: each wire value paired with the discriminant const of the branch
// it selects. Returns nil when the union declares no usable discriminator.
//
// The parse phase records only the wire value on each branch, because the const
// name depends on the union's final Go name and on accessor-name deduplication,
// both settled by the time convertType runs. Branch order is the spec's
// declaration order (see resolveUnionType), so the emitted switch is stable.
func convertDiscriminator(gt *goType) *ir.UnionDiscriminator {
	if gt.Discriminator == nil {
		return nil
	}
	out := &ir.UnionDiscriminator{
		PropertyName: gt.Discriminator.PropertyName,
		DefaultValue: gt.Discriminator.DefaultValue,
		Branches:     make([]ir.DiscriminatorBranch, 0, len(gt.Branches)),
	}
	for _, b := range gt.Branches {
		if b.DiscriminatorValue == "" {
			// resolveUnionType only sets Discriminator when every surviving
			// branch carries a value (see discriminatorStillCovers), so this is
			// unreachable; skip rather than emit a case with an empty literal.
			continue
		}
		constName := unionConst(gt.Name, b.Name)
		out.Branches = append(out.Branches, ir.DiscriminatorBranch{
			Value:              b.DiscriminatorValue,
			Const:              constName,
			Name:               b.Name,
			GoType:             b.GoType,
			DiscriminatorField: b.DiscriminatorField,
		})
		if b.DiscriminatorValue == gt.Discriminator.DefaultValue {
			out.DefaultConst = constName
		}
	}
	return out
}

// resolveErrorWrappers returns the partial-failure wrapper-schema names
// for an operation. The bundled spec ships with the proposed
// x-error-responses extension; until upstream merges, we fall back to
// the local errwrap catalog so plugin operations and other ops that
// haven't been annotated still get coverage when the local hardcoded
// map knows about them.
func resolveErrorWrappers(op *apiOperation) []string {
	if len(op.ErrorWrappers) > 0 {
		return op.ErrorWrappers
	}
	return errwrap.For(op.Group)
}
