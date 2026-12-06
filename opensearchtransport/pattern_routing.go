// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchtransport

import "strings"

// isIndexPattern reports whether a request-path index segment names more than
// one index: a wildcard or a comma list.
func isIndexPattern(key string) bool {
	return strings.ContainsAny(key, "*,")
}

// matchIndexWildcard reports whether name matches pattern under OpenSearch
// simple-match rules, where '*' is the only metacharacter.
func matchIndexWildcard(pattern, name string) bool {
	for {
		star := strings.IndexByte(pattern, '*')
		if star < 0 {
			return pattern == name
		}
		if !strings.HasPrefix(name, pattern[:star]) {
			return false
		}
		name = name[star:]
		pattern = pattern[star+1:]
		// Collapse consecutive stars.
		for len(pattern) > 0 && pattern[0] == '*' {
			pattern = pattern[1:]
		}
		if pattern == "" {
			return true
		}
		// Next literal run: find its first occurrence, then continue.
		next := pattern
		if i := strings.IndexByte(pattern, '*'); i >= 0 {
			next = pattern[:i]
		}
		at := strings.Index(name, next)
		if at < 0 {
			return false
		}
		if !strings.Contains(pattern, "*") {
			// Final literal run must anchor at the end of name.
			return strings.HasSuffix(name, pattern)
		}
		name = name[at:]
	}
}

// resolvablePattern reports whether every comma-separated element of key can
// be resolved safely. It is false for an exclusion ("-x"), date math ("<x>"),
// "_all", or an empty element.
func resolvablePattern(key string) bool {
	for e := range strings.SplitSeq(key, ",") {
		if e == "" || e[0] == '-' || e[0] == '<' || e == "_all" {
			return false
		}
	}
	return true
}

// patternScanCost is the number of glob matches resolving key costs against
// indexCount indexes. A key with no '*' resolves by direct lookup and an
// unresolvable key is never scanned, so both cost nothing.
func patternScanCost(key string, indexCount int) int {
	if !strings.Contains(key, "*") || !resolvablePattern(key) {
		return 0
	}
	return indexCount
}

// resolveIndexPattern tallies, per node, the shards of every index in
// placement that key selects. ok is false when the key cannot be resolved
// safely, in which case callers keep today's routing: see
// [resolvablePattern], plus an exact name absent from placement (alias or data
// stream) and no matching shards. A wrong tally can only pick a worse
// coordinator, never change results.
//
// A glob that does not start with '.' skips names that do, as OpenSearch does
// for dot-prefixed indexes. Each index counts once however many elements
// select it.
func resolveIndexPattern(key string, placement map[string]*indexShardPlacement) (map[string]*shardNodeInfo, bool) {
	if !resolvablePattern(key) {
		return nil, false
	}
	for e := range strings.SplitSeq(key, ",") {
		if _, ok := placement[e]; !ok && !strings.Contains(e, "*") {
			return nil, false
		}
	}

	nodes := make(map[string]*shardNodeInfo)
	add := func(p *indexShardPlacement) {
		for node, info := range p.Nodes {
			agg := nodes[node]
			if agg == nil {
				agg = &shardNodeInfo{}
				nodes[node] = agg
			}
			agg.Primaries += info.Primaries
			agg.Replicas += info.Replicas
		}
	}
	if !strings.Contains(key, "*") {
		// Direct lookup; a repeated name counts once. key[:len(key)-len(rest)]
		// is the list before e.
		rest := key
		for rest != "" {
			e, after, _ := strings.Cut(rest, ",")
			if !listHas(key[:len(key)-len(rest)], e) {
				add(placement[e])
			}
			rest = after
		}
	} else {
		selects := listSelects
		if !strings.Contains(key, ",") {
			// A lone glob skips the per-index scan for commas.
			selects = elemSelects
		}
		for name, p := range placement {
			if selects(key, name) {
				add(p)
			}
		}
	}
	if len(nodes) == 0 {
		return nil, false
	}
	return nodes, true
}

// listHas reports whether the comma list has elem as one of its elements.
func listHas(list, elem string) bool {
	for e := range strings.SplitSeq(list, ",") {
		if e == elem {
			return true
		}
	}
	return false
}

// listSelects reports whether any element of the comma list key selects name.
func listSelects(key, name string) bool {
	for e := range strings.SplitSeq(key, ",") {
		if elemSelects(e, name) {
			return true
		}
	}
	return false
}

func elemSelects(elem, name string) bool {
	if !strings.Contains(elem, "*") {
		return elem == name
	}
	if name != "" && name[0] == '.' && elem[0] != '.' {
		return false
	}
	return matchIndexWildcard(elem, name)
}
