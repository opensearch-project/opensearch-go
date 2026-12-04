// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchtransport

import (
	"slices"
	"strings"
)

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

// patternElems splits a pattern key into its comma-separated elements. ok is
// false for a key that cannot be resolved safely: an exclusion ("-x"), date
// math ("<x>"), "_all", or an empty element.
func patternElems(key string) ([]string, bool) {
	elems := strings.Split(key, ",")
	for _, e := range elems {
		if e == "" || e[0] == '-' || e[0] == '<' || e == "_all" {
			return nil, false
		}
	}
	return elems, true
}

// patternScanCost is the number of glob matches resolving key costs against
// indexCount indexes. A key with no '*' resolves by direct lookup and an
// unresolvable key is never scanned, so both cost nothing.
func patternScanCost(key string, indexCount int) int {
	if !strings.Contains(key, "*") {
		return 0
	}
	if _, ok := patternElems(key); !ok {
		return 0
	}
	return indexCount
}

// resolveIndexPattern tallies, per node, the shards of every index in
// placement that key selects. ok is false when the key cannot be resolved
// safely, in which case callers keep today's routing: see [patternElems], plus
// an exact name absent from placement (alias or data stream) and no matching
// shards. A wrong tally can only pick a worse coordinator, never change
// results.
//
// A glob that does not start with '.' skips names that do, as OpenSearch does
// for dot-prefixed indexes. Each index counts once however many elements
// select it.
func resolveIndexPattern(key string, placement map[string]*indexShardPlacement) (map[string]*shardNodeInfo, bool) {
	elems, ok := patternElems(key)
	if !ok {
		return nil, false
	}
	var globs []string
	for _, e := range elems {
		if strings.Contains(e, "*") {
			globs = append(globs, e)
		} else if _, ok := placement[e]; !ok {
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
	if len(globs) == 0 {
		// Direct lookup; a repeated name counts once.
		for i, e := range elems {
			if !slices.Contains(elems[:i], e) {
				add(placement[e])
			}
		}
	} else {
		for name, p := range placement {
			if slices.ContainsFunc(elems, func(e string) bool { return elemSelects(e, name) }) {
				add(p)
			}
		}
	}
	if len(nodes) == 0 {
		return nil, false
	}
	return nodes, true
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
