// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package ir

import (
	"strings"
	"sync"
)

// KeyStep says how a SchemaKey was reached from its parent.
type KeyStep uint8

const (
	// StepRoot is a key with no parent: a component schema, or a request or
	// response body the generator names for its operation.
	StepRoot KeyStep = iota
	// StepProperty is a named property of the parent object.
	StepProperty
	// StepItem is the item schema of the parent array.
	StepItem
	// StepValue is the value schema of the parent map.
	StepValue
	// StepBranch is a named branch of the parent union.
	StepBranch
)

// SchemaKey identifies a schema by the path the generator walked to reach it:
// a root, then a step at a time. Keys are comparable, and two keys are equal
// exactly when they were built by the same steps from the same root.
//
// [SchemaKey.String] joins the path into one string for naming and
// diagnostics, and that joined form is not unique: a property named
// "routing.index" and the property "index" of a property "routing" both join
// to "<root>.routing.index", as do a property named "fooItem" and the items of
// "foo". A SchemaKey keeps each apart.
//
// The zero SchemaKey identifies no schema.
type SchemaKey struct {
	n *keyNode
}

// keyNode is one step of a key's path. Nodes are interned, so that one path is
// always one node and comparing node pointers compares whole paths.
type keyNode struct {
	parent *keyNode
	step   KeyStep
	name   string
	// joined is the path's joined form, rendered once when the node is interned.
	joined string
}

type keyEdge struct {
	parent *keyNode
	step   KeyStep
	name   string
}

// keyIntern holds every key ever built and never shrinks. That is fine for a
// generator run, which builds a bounded set of keys and exits.
//
//nolint:gochecknoglobals // the intern table must be shared for keys to compare equal
var keyIntern = struct {
	sync.Mutex
	nodes map[keyEdge]*keyNode
}{nodes: make(map[keyEdge]*keyNode)}

func intern(parent *keyNode, step KeyStep, name string) SchemaKey {
	e := keyEdge{parent: parent, step: step, name: name}

	keyIntern.Lock()
	defer keyIntern.Unlock()

	if n, ok := keyIntern.nodes[e]; ok {
		return SchemaKey{n: n}
	}
	n := &keyNode{parent: parent, step: step, name: name, joined: join(parent, step, name)}
	keyIntern.nodes[e] = n

	return SchemaKey{n: n}
}

// join renders a step onto its parent's joined form: "." before a property or
// a branch, "Item" after an array, "Value" after a map.
func join(parent *keyNode, step KeyStep, name string) string {
	if parent == nil {
		return name
	}
	switch step {
	case StepProperty, StepBranch:
		return parent.joined + "." + name
	case StepItem:
		return parent.joined + "Item"
	case StepValue:
		return parent.joined + "Value"
	case StepRoot:
	}

	return name
}

// RootKey returns the key of a component schema, or of a body the generator
// names for its operation, from its name, such as
// "cluster.health___IndexHealthStats". An empty name is the zero key.
func RootKey(name string) SchemaKey {
	if name == "" {
		return SchemaKey{}
	}

	return intern(nil, StepRoot, name)
}

// Property returns the key of k's property name.
func (k SchemaKey) Property(name string) SchemaKey {
	return intern(k.n, StepProperty, name)
}

// Item returns the key of k's array items.
func (k SchemaKey) Item() SchemaKey {
	return intern(k.n, StepItem, "")
}

// Value returns the key of k's map values.
func (k SchemaKey) Value() SchemaKey {
	return intern(k.n, StepValue, "")
}

// Branch returns the key of k's union branch name.
func (k SchemaKey) Branch(name string) SchemaKey {
	return intern(k.n, StepBranch, name)
}

// IsZero reports whether k is the zero key, which identifies no schema.
func (k SchemaKey) IsZero() bool {
	return k.n == nil
}

// String returns k's path joined into one string: the root's name, then
// ".<name>" for each property or branch, "Item" for array items and "Value" for
// map values. Distinct keys may share a joined form; compare keys, not strings.
func (k SchemaKey) String() string {
	if k.n == nil {
		return ""
	}

	return k.n.joined
}

// Step returns how k was reached from its parent: StepRoot for a root and for
// the zero key.
func (k SchemaKey) Step() KeyStep {
	if k.n == nil {
		return StepRoot
	}

	return k.n.step
}

// Name returns the name of k's last step: the root's name, or the property's
// or branch's. It is empty for array items, map values and the zero key.
func (k SchemaKey) Name() string {
	if k.n == nil {
		return ""
	}

	return k.n.name
}

// Parent returns the key k was reached from, and false for a root or the zero
// key.
func (k SchemaKey) Parent() (SchemaKey, bool) {
	if k.n == nil || k.n.parent == nil {
		return SchemaKey{}, false
	}

	return SchemaKey{n: k.n.parent}, true
}

// Root returns the root k was reached from, k itself for a root.
func (k SchemaKey) Root() SchemaKey {
	n := k.n
	for n != nil && n.parent != nil {
		n = n.parent
	}

	return SchemaKey{n: n}
}

// Group returns the group of k's root: the part of its name before "___", such
// as "cluster.health" for "cluster.health___IndexHealthStats". It is empty for
// a root name with no "___" and for the zero key.
func (k SchemaKey) Group() string {
	group, _, ok := strings.Cut(k.Root().Name(), "___")
	if !ok {
		return ""
	}

	return group
}

// Local returns the part of a root's name after "___", the schema's own name
// within its group, such as "IndexHealthStats". It is empty for a key that is
// not a root, which has no name of its own in a group.
func (k SchemaKey) Local() string {
	if k.n == nil || k.n.parent != nil {
		return ""
	}
	_, local, ok := strings.Cut(k.n.name, "___")
	if !ok {
		return ""
	}

	return local
}

// NestedUnder reports whether k is reached from parent through a property or a
// union branch of parent, at any depth below it. An item or value schema of
// parent is not, nor anything reached from one.
func (k SchemaKey) NestedUnder(parent SchemaKey) bool {
	if k.n == nil || parent.n == nil {
		return false
	}
	for n := k.n; n.parent != nil; n = n.parent {
		if n.parent == parent.n {
			return n.step == StepProperty || n.step == StepBranch
		}
	}

	return false
}
