// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.
//
// Modifications Copyright OpenSearch Contributors. See
// GitHub history for details.

// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package opensearchtransport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	json "github.com/opensearch-project/opensearch-go/v5/internal/jsonx"
	ospath "github.com/opensearch-project/opensearch-go/v5/internal/path"
)

// errDiscoveryEmpty is returned by getNodesInfo when the /_nodes response
// reports zero successful nodes. Callers should retry; the existing
// connection pool is left untouched.
var errDiscoveryEmpty = errors.New("discovery returned zero successful nodes")

// errDiscoveryInterrupted is returned to a waiting caller when the discovery
// it blocked on was aborted by the cancellation of the goroutine that ran it,
// rather than by the waiter's own context. The waiter's context is still
// healthy, so it must not inherit the runner's context.Canceled (which would
// look like the waiter's own cancellation and could suppress a legitimate
// retry); it receives this sentinel instead and may retry discovery.
var errDiscoveryInterrupted = errors.New("discovery interrupted by another caller's cancellation")

// Node role constants matching upstream OpenSearch server definitions.
const (
	// RoleData nodes store and retrieve data, perform indexing, searching, and
	// aggregating operations on local shards. Available since OpenSearch 1.0.
	// See: https://docs.opensearch.org/latest/install-and-configure/configuring-opensearch/configuration-system/
	RoleData = "data"

	// RoleIngest nodes pre-process data before storing via ingest pipelines.
	// Available since OpenSearch 1.0.
	// See: https://docs.opensearch.org/latest/install-and-configure/configuring-opensearch/configuration-system/
	RoleIngest = "ingest"

	// RoleClusterManager nodes manage overall cluster operations, cluster state,
	// index creation/deletion, node health checks, and shard allocation.
	// Available since OpenSearch 1.0.
	// See: https://docs.opensearch.org/latest/install-and-configure/configuring-opensearch/configuration-system/
	RoleClusterManager = "cluster_manager"

	// RoleRemoteClusterClient nodes can act as cross-cluster clients and connect
	// to remote clusters. Available since OpenSearch 1.0 (based on Elasticsearch 7.8.0).
	// See: https://docs.opensearch.org/latest/install-and-configure/configuring-opensearch/configuration-system/
	RoleRemoteClusterClient = "remote_cluster_client"

	// RoleSearch nodes are dedicated to hosting search replica shards, allowing
	// separation of search workloads from indexing workloads. Added in OpenSearch 3.0.0-beta1.
	//
	// IMPORTANT: This role cannot be combined with any other node role. This restriction
	// has been enforced since OpenSearch 3.0.0-beta1.
	//
	// For searchable snapshots, use RoleWarm instead (recommended in OpenSearch 3.0+).
	// See: https://docs.opensearch.org/latest/tuning-your-cluster/separate-index-and-search-workloads/
	RoleSearch = "search"

	// RoleWarm nodes provide access to warm indices and searchable snapshots.
	// Added in OpenSearch 2.4. In OpenSearch 3.0+, warm role replaces search role
	// for searchable snapshot functionality.
	// See: https://docs.opensearch.org/latest/tuning-your-cluster/index/
	RoleWarm = "warm"

	// RoleML nodes are dedicated to running machine learning tasks and models.
	// This is a dynamic role added by the ML Commons plugin, not a built-in server role.
	// Available when ML Commons plugin is installed (typically OpenSearch 1.3+).
	// See: https://docs.opensearch.org/latest/ml-commons-plugin/cluster-settings/
	RoleML = "ml"

	// RoleCoordinatingOnly represents nodes with no explicit roles (node.roles: []).
	// These nodes delegate client requests to shards on data nodes and aggregate results.
	// This is not a built-in role but a derived state when no roles are specified.
	// Available since OpenSearch 1.0 as a configuration pattern.
	// See: https://docs.opensearch.org/latest/install-and-configure/configuring-opensearch/configuration-system/
	RoleCoordinatingOnly = "coordinating_only"

	// RoleMaster is the deprecated role name for cluster manager nodes.
	//
	// Deprecated: Use RoleClusterManager instead.
	// See: https://docs.opensearch.org/latest/install-and-configure/configuring-opensearch/configuration-system/
	RoleMaster = "master"
)

// roleSet represents a set of node roles for efficient O(1) role lookups.
type roleSet map[string]struct{}

// workRoles defines node roles that perform actual work (data processing, storage, or search).
// Used to distinguish dedicated cluster managers from nodes that handle client requests.
// This matches the Java client's NodeSelector.SKIP_DEDICATED_CLUSTER_MASTERS logic.
//
//nolint:gochecknoglobals // This global constant defines the standard work roles
var workRoles = []string{
	RoleData,   // stores and retrieves data
	RoleIngest, // processes incoming data
	RoleWarm,   // handles warm/cold data storage
	RoleSearch, // dedicated search processing
	RoleML,     // machine learning tasks
}

// newRoleSet creates a roleSet from a slice of role names.
func newRoleSet(roles []string) roleSet {
	rs := make(roleSet, len(roles))
	for _, role := range roles {
		rs[role] = struct{}{}
		if role == RoleMaster {
			// Alias deprecated "master" role to "cluster_manager" for internal checks,
			// so only a single check is needed for "cluster_manager" elsewhere in the library.
			rs[RoleClusterManager] = struct{}{}
		}
	}
	return rs
}

// has reports whether the roleSet contains the named role.
func (rs roleSet) has(roleName string) bool {
	_, exists := rs[roleName]
	return exists
}

// toSlice returns the roles as a sorted string slice.
func (rs roleSet) toSlice() []string {
	if len(rs) == 0 {
		return nil
	}

	roles := make([]string, 0, len(rs))
	for role := range rs {
		// Skip the internal cluster_manager alias added for deprecated master role
		if role == RoleClusterManager {
			// Check if this was added as an alias for deprecated master role
			if _, hasMaster := rs[RoleMaster]; hasMaster {
				continue // Skip the alias, keep only the original master role
			}
		}
		roles = append(roles, role)
	}

	// Sort roles alphabetically for consistent ordering
	slices.Sort(roles)
	return roles
}

// isDedicatedClusterManager implements the logic from upstream Java client
// NodeSelector.SKIP_DEDICATED_CLUSTER_MASTERS to determine if a node should be skipped.
// It returns true for nodes that are cluster-manager eligible but have no "work" roles
// (i.e., roles that actually process/store data or handle requests).
// This matches OpenSearch server's SniffConnectionStrategy.DEFAULT_NODE_PREDICATE behavior.
func (rs roleSet) isDedicatedClusterManager() bool {
	// Must be cluster manager eligible first
	if !rs.has(RoleClusterManager) {
		return false
	}

	return !slices.ContainsFunc(workRoles, rs.has)
}

// Discoverable defines the interface for transports supporting node discovery.
type Discoverable interface {
	DiscoverNodes(ctx context.Context) error
}

// nodeInfoHTTP represents the HTTP configuration from node info.
type nodeInfoHTTP struct {
	PublishAddress string `json:"publish_address"` // Available since OpenSearch 1.0.0
}

// nodeInfoOS represents the OS configuration from node info.
type nodeInfoOS struct {
	AllocatedProcessors *int `json:"allocated_processors"` // Available since OpenSearch 1.0.0
}

// nodeInfoThreadPool represents the configuration for a single thread pool
// from the /_nodes/_local/http,os,thread_pool response.
type nodeInfoThreadPool struct {
	Type      string `json:"type"`                 // "fixed", "scaling", "resizable"
	Size      int    `json:"size,omitempty"`       // configured size (fixed/resizable)
	QueueSize int    `json:"queue_size"`           // queue capacity (-1 = unbounded)
	Core      int    `json:"core,omitempty"`       // min threads (scaling pools)
	Max       int    `json:"max,omitempty"`        // max threads (scaling/resizable)
	KeepAlive string `json:"keep_alive,omitempty"` // idle timeout
}

// nodeInfo represents a node discovered via the /_nodes API.
type nodeInfo struct {
	ID         string         `json:"id"`      // Available since OpenSearch 1.0.0
	Name       string         `json:"name"`    // Available since OpenSearch 1.0.0
	Version    string         `json:"version"` // Available since OpenSearch 1.0.0
	url        *url.URL       // Client-side field, not from server
	Roles      []string       `json:"roles"`        // Available since OpenSearch 1.0.0
	Attributes map[string]any `json:"attributes"`   // Available since OpenSearch 1.0.0
	HTTP       nodeInfoHTTP   `json:"http"`         // Available since OpenSearch 1.0.0
	OS         *nodeInfoOS    `json:"os,omitempty"` // Present in /_nodes/_local/http,os responses; nil from /_nodes/http

	// ThreadPool maps pool name -> configuration. Present in
	// /_nodes/_local/http,os,thread_pool responses; nil from /_nodes/http.
	ThreadPool map[string]nodeInfoThreadPool `json:"thread_pool,omitempty"`

	// Internal fields (not part of JSON)
	roleSet   roleSet
	rewritten bool // true when AddressResolverFunc rewrote the URL
}

// _NodesMeta is the "_nodes" metadata envelope returned by all
// /_nodes/* endpoints. It reports how many nodes were contacted
// (Total), how many responded successfully (Successful), and how
// many timed out or errored (Failed).
//
// Example:
//
//	"_nodes": { "total": 3, "successful": 1, "failed": 2 }
type _NodesMeta struct {
	Total      int               `json:"total"`
	Successful int               `json:"successful"`
	Failed     int               `json:"failed"`
	Failures   []json.RawMessage `json:"failures,omitempty"`
}

// formatFailures returns a compact JSON representation of the _nodes failures
// array for inclusion in error messages. Returns "[]" when no failures are present.
func (m *_NodesMeta) formatFailures() string {
	if len(m.Failures) == 0 {
		return "[]"
	}
	b, err := json.Marshal(m.Failures)
	if err != nil {
		return fmt.Sprintf("[<%d failures, marshal error: %v>]", len(m.Failures), err)
	}
	return string(b)
}

// DiscoverNodes reloads the client connections by fetching information from
// the cluster. If another discovery is already in progress, DiscoverNodes
// blocks until that discovery completes (or ctx is cancelled) and returns
// its result.
func (tr *Transport) DiscoverNodes(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	tr.discoverMu.Lock()

	if tr.discoverMu.inProgress {
		// Another goroutine is running discovery. Wait for it using
		// sync.Cond + context.AfterFunc so that context cancellation
		// wakes us even though Cond.Wait is not context-aware.
		stopf := context.AfterFunc(ctx, func() {
			tr.discoverMu.Lock()
			defer tr.discoverMu.Unlock()
			tr.discoverMu.cond.Broadcast()
		})
		defer stopf()

		for tr.discoverMu.inProgress {
			tr.discoverMu.cond.Wait()
			if ctx.Err() != nil {
				tr.discoverMu.Unlock()
				return ctx.Err()
			}
		}
		err := tr.discoverMu.lastErr
		tr.discoverMu.Unlock()
		// If our own context was cancelled (it can race the final
		// Broadcast and skip the in-loop check), that takes precedence.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Otherwise the discovery we waited on may have been aborted by the
		// runner's context, not ours. Don't inherit a cancellation we never
		// initiated -- report a retryable sentinel instead.
		if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return errDiscoveryInterrupted
		}
		return err
	}

	// We won the race: start discovery.
	// Lock is held — doDiscoverNodes takes ownership and releases it.
	return tr.doDiscoverNodes(ctx)
}

// tryDiscoverNodes attempts to start a discovery cycle. If discovery is
// already in progress it returns nil immediately without waiting.
//
// This is used by the internal discoveryLoop, which must never block on
// another discovery. It could be exported in the future if callers need
// fire-and-forget semantics on the public API.
func (tr *Transport) tryDiscoverNodes(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	tr.discoverMu.Lock()
	if tr.discoverMu.inProgress {
		tr.discoverMu.Unlock()
		return nil
	}
	// Lock is held — doDiscoverNodes takes ownership and releases it.
	return tr.doDiscoverNodes(ctx)
}

// doDiscoverNodes performs the discovery work.
//
// Called with tr.discoverMu held. It sets inProgress = true, releases the
// lock for I/O, then re-acquires it on completion to clear inProgress,
// store the result, and wake any waiters.
func (tr *Transport) doDiscoverNodes(ctx context.Context) error {
	tr.discoverMu.inProgress = true
	tr.discoverMu.Unlock()

	var discoverErr error
	defer func() {
		tr.discoverMu.Lock()
		tr.discoverMu.inProgress = false
		tr.discoverMu.lastErr = discoverErr
		tr.discoverMu.cond.Broadcast()
		tr.discoverMu.Unlock()
	}()

	discovered, err := tr.getNodesInfo(ctx)
	if err != nil {
		Debug().Err(err).Msg("Error getting nodes info")
		discoverErr = fmt.Errorf("discovery: get nodes: %w", err)
		return discoverErr
	}

	// If the context was cancelled mid-resolution, the resolver paths may
	// have returned a partial node list (the cancelled goroutines silently
	// drop their slots). Letting that partial list flow into
	// updateConnectionPool would treat the missing nodes as departed and
	// evict their healthy connections. Bail out before that happens.
	if err := ctx.Err(); err != nil {
		discoverErr = fmt.Errorf("discovery: %w", err)
		return discoverErr
	}

	tr.mu.RLock()
	connPool := tr.mu.connectionPool
	tr.mu.RUnlock()
	isColdStart := connPool == nil

	if isColdStart {
		if err := tr.nodeDiscoveryAsyncStart(ctx, discovered); err != nil {
			discoverErr = err
			return discoverErr
		}
	} else {
		if err := tr.nodeDiscovery(ctx, discovered); err != nil {
			discoverErr = err
			return discoverErr
		}
	}

	// Fetch shard placement data for scored routing. This is non-blocking:
	// if /_cat/shards fails (e.g., missing permissions), scored routing
	// continues with minFanOut and no shard-aware partitioning.
	if tr.router != nil {
		tr.fetchAndUpdateShardPlacement(ctx)
	}

	// Sync dead lists in policy pools. The allConns pool's scheduleResurrect
	// handles health checking and sets lcActive, but policy pools have their
	// own dead lists and no independent resurrection timers. The allConns pool
	// also triggers this sync when it resurrects a connection (see
	// syncRouterAfterResurrect), which covers the time between discoveries and
	// clients that have periodic discovery turned off. CheckDead gives
	// each policy pool a chance to notice that shared *Connections have been
	// resurrected (fast path: lifecycle-bit check, no I/O) or to perform its
	// own health checks (slow path: parallel HTTP probes).
	if tr.router != nil {
		if err := tr.router.CheckDead(ctx, tr.DefaultHealthCheck); err != nil {
			Debug().Err(err).Msg("DiscoverNodes: router.CheckDead")
		}
	}

	// Expire the zombie-resurrection grace on connections that have been dead
	// too long, so a node that never comes back stops being blindly retried.
	tr.resetDeadConnViability()

	// Rotate standby connections after discovery completes.
	// This piggybacks on the discovery interval rather than using a separate timer.
	// Each rotation health-checks one standby and, if healthy, swaps it with a random active.
	// Routes through the router when available so policy pools (which actually have
	// standby partitions) are rotated -- the allConns pool auto-scales its cap to
	// pool size, so it never has standby connections.
	if tr.activeListCap > 0 && tr.standbyRotationInterval >= 0 {
		tr.rotateStandbyConnections(ctx)
	}

	return nil
}

// rotateStandbyConnections performs one standby rotation cycle, health-checking
// a standby connection and swapping it with a random active connection.
func (tr *Transport) rotateStandbyConnections(ctx context.Context) {
	if tr.router != nil {
		if n, err := tr.router.RotateStandby(ctx, tr.standbyRotationCount); err != nil {
			Debug().
				Int("rotated", n).
				Int("requested", tr.standbyRotationCount).
				Err(err).
				Msg("DiscoverNodes: router.RotateStandby rotated standby connections")
		}
		return
	}

	tr.mu.RLock()
	pool, ok := tr.mu.connectionPool.(*multiServerPool)
	tr.mu.RUnlock()

	if ok && pool != nil {
		if n, err := pool.rotateStandby(ctx, tr.standbyRotationCount); err != nil {
			Debug().
				Int("rotated", n).
				Int("requested", tr.standbyRotationCount).
				Err(err).
				Msg("DiscoverNodes: pool.rotateStandby rotated standby connections")
		}
	}
}

// nodeDiscoveryAsyncStart handles discovery with asynchronous connection startup - prioritizes fast startup.
func (tr *Transport) nodeDiscoveryAsyncStart(ctx context.Context, discovered []nodeInfo) error {
	// Async start - assume all connections are ready for fast startup
	readyConnections := make([]*Connection, 0, len(discovered))

	for _, node := range discovered {
		conn := tr.createConnection(node)
		readyConnections = append(readyConnections, conn)

		// Async health check - will be handled by normal pool mechanics
		go func(conn *Connection) {
			tr.healthCheckWithRetries(ctx, conn, tr.discoveryHealthCheckRetries)
		}(conn)
	}

	// Cold start -- no existing connections to compare timestamps against.
	return tr.updateConnectionPool(ctx, time.Time{}, readyConnections, []*Connection{})
}

// nodeDiscovery handles discovery for running clusters -- reuses existing connections.
//
// This function resolves each discovered node against the current connection pool,
// establishing a POINTER-IDENTITY CONTRACT that updateConnectionPool relies on:
//
//   - Same pointer (reused): the node's identity (ID, Name, Roles) is unchanged.
//     The existing *Connection is passed through, preserving all accumulated state
//     (RTT ring, allocatedProcessors, warmup progress, load estimates, etc.).
//
//   - New pointer (replaced): the node is new or its identity changed (different ID,
//     Name, or Roles). A fresh *Connection is created via createConnection() and placed
//     on the dead list. The pool's scheduleResurrect -> performHealthCheck ->
//     resurrectWithLock flow handles health checking and promotion; a
//     singleServerPool has none, so updateConnectionPool probes its node instead.
//
// updateConnectionPool uses this contract: oldConn == newConn means unchanged,
// oldConn != newConn means remove+add (regardless of role comparison).
func (tr *Transport) nodeDiscovery(ctx context.Context, discovered []nodeInfo) error {
	// Build lookup of existing connections by URL to resolve pointers.
	tr.mu.RLock()
	currentPool := tr.mu.connectionPool
	tr.mu.RUnlock()

	currentByURL := make(map[string]*Connection)
	if currentPool != nil {
		for _, u := range currentPool.URLs() {
			urlStr := u.String()
			if conn := tr.findConnectionByURL(currentPool, urlStr); conn != nil {
				currentByURL[urlStr] = conn
			}
		}
	}

	// Resolve connections: reuse existing pointer or create new (dead).
	readyConnections := make([]*Connection, 0, len(discovered))
	deadConnections := make([]*Connection, 0, len(discovered))

	for _, node := range discovered {
		node.roleSet = newRoleSet(node.Roles)

		existing, found := currentByURL[node.url.String()]
		if found && canReuseConnection(existing, node) {
			// A version change is not an identity change, so the connection
			// stays and takes the node's current version.
			if node.Version != "" {
				existing.storeVersion(node.Version)
			}
			readyConnections = append(readyConnections, existing)
			continue
		}

		// New node or identity changed -- create as dead, pool resurrection handles the rest
		conn := tr.createConnection(node)
		deadConnections = append(deadConnections, conn)
	}

	return tr.updateConnectionPool(ctx, time.Time{}, readyConnections, deadConnections)
}

// canReuseConnection returns true if the existing connection matches the
// discovered node's identity (ID, Name, Roles). If any of these differ, the
// node was replaced or reconfigured and a new Connection should be created.
// URL is already matched by the caller's map lookup.
func canReuseConnection(conn *Connection, node nodeInfo) bool {
	if conn.ID != node.ID {
		return false
	}
	if conn.Name != node.Name {
		return false
	}
	return slices.Compare(conn.Roles.toSlice(), node.roleSet.toSlice()) == 0
}

// createConnection creates a Connection from nodeInfo with proper role processing.
// New connections start in lcDead state so that the allConns pool's partition logic
// can distinguish them from reused connections (which retain their policy-pool
// lifecycle -- lcActive, lcStandby, etc.). The caller is responsible for
// transitioning new connections to the appropriate lifecycle after health checking.
func (tr *Transport) createConnection(node nodeInfo) *Connection {
	// Build role set for efficient O(1) lookups
	node.roleSet = newRoleSet(node.Roles)

	initialState := lcDead | lcNeedsWarmup | lcNeedsHardware

	conn := &Connection{
		URL:        node.url,
		URLString:  node.url.String(),
		hostPort:   hostPrefixOf(node.url),
		ID:         node.ID,
		Name:       node.Name,
		Roles:      node.roleSet,
		Attributes: node.Attributes,
		Rewritten:  node.rewritten,
	}
	conn.estLoad.clock = realClock{}
	conn.weight.Store(1)
	conn.rttRing = newRTTRing(tr.rttRingSize)

	if node.Version != "" {
		conn.storeVersion(node.Version)
	}

	// Store allocated_processors if present (populated when nodeInfo was parsed
	// from a /_nodes/_local/http,os,thread_pool response; nil from /_nodes/http discovery).
	if node.OS != nil && node.OS.AllocatedProcessors != nil {
		conn.storeAllocatedProcessors(*node.OS.AllocatedProcessors)
		initialState &^= lcNeedsHardware // hardware info obtained
	}

	// Store thread pool sizes if present (same response as OS data).
	storeThreadPoolSizes(conn, node.ThreadPool)

	conn.state.Store(int64(newConnState(initialState)))
	return conn
}

// storeThreadPoolSizes iterates a node's thread pool configuration and
// stores each pool's effective size as the cwnd ceiling on the connection.
// Scaling pools report max instead of size; whichever is positive is used.
// Called from createConnection and hardwareInfoHealthCheck.
func storeThreadPoolSizes(conn *Connection, pools map[string]nodeInfoThreadPool) {
	for name, tp := range pools {
		size := tp.Size
		if size <= 0 && tp.Max > 0 {
			size = tp.Max // scaling pools report max, not size
		}
		if size > 0 {
			conn.storeMaxCwnd(name, size)
			conn.storeMaxQueue(name, tp.QueueSize)
		}
	}
}

// updateConnectionPool atomically updates the connection pool with new connection information
// and notifies the router of cluster topology changes.
//
// healthCheckedAt is the timestamp before health checks began. When reusing an existing
// Connection object whose deadSince predates healthCheckedAt, the more recent health check
// result wins and the connection is resurrected. If deadSince is newer (set concurrently
// during the health check window), the dead state is preserved. Zero means no timestamp
// comparison (cold start -- no existing connections to compare against).
func (tr *Transport) updateConnectionPool(
	ctx context.Context, healthCheckedAt time.Time, readyConnections, deadConnections []*Connection,
) error {
	totalNodes := len(readyConnections) + len(deadConnections)
	allConnections := make([]*Connection, 0, totalNodes)
	allConnections = append(allConnections, readyConnections...)
	allConnections = append(allConnections, deadConnections...)

	// Get current connections with their role information for diff calculation
	tr.mu.RLock()
	currentPool := tr.mu.connectionPool
	tr.mu.RUnlock()

	var currentConnectionsByURL map[string]*Connection
	// duplicates holds pool connections that share a URL with the one kept in
	// currentConnectionsByURL, as when Config.URLs lists a URL twice. The final
	// pool holds one connection per URL, so they are always removed.
	var duplicates []*Connection

	if currentPool != nil {
		currentURLs := currentPool.URLs()

		// Pre-size map based on current pool size
		currentConnectionsByURL = make(map[string]*Connection, len(currentURLs))

		// Get actual connections from the pool to preserve old role information
		// Old connections are needed to detect role changes
		for _, urlPtr := range currentURLs {
			url := urlPtr.String()
			// Try to find this URL in the current pool
			if conn := tr.findConnectionByURL(currentPool, url); conn != nil {
				currentConnectionsByURL[url] = conn
			}
		}
	} else {
		currentConnectionsByURL = make(map[string]*Connection)
	}

	if pool, ok := currentPool.(*multiServerPool); ok {
		poolConns := pool.connections()
		// At most one kept connection per URL, so the rest are duplicates. The
		// pool can change between the two reads, so never size below zero.
		duplicates = make([]*Connection, 0, max(0, len(poolConns)-len(currentConnectionsByURL)))
		for _, conn := range poolConns {
			if currentConnectionsByURL[conn.URL.String()] != conn {
				duplicates = append(duplicates, conn)
			}
		}
	}

	// Build map of new connections by URL
	newConnectionsByURL := make(map[string]*Connection, totalNodes)
	for _, conn := range allConnections {
		newConnectionsByURL[conn.URL.String()] = conn
	}

	// Calculate diffs: added, removed, unchanged
	//
	// POINTER-IDENTITY CONTRACT (established by nodeDiscovery):
	//   oldConn == newConn  -> unchanged (same node, same identity)
	//   oldConn != newConn  -> remove+add (node replaced or reconfigured)
	//   newConn not in old  -> add (brand new node)
	//   oldConn not in new  -> remove (node departed)
	//
	// nodeDiscovery resolves discovered nodes against the current pool's
	// connections. When a node's identity (ID, Name, Roles) matches, it passes
	// the existing *Connection pointer. When identity differs, it creates a new
	// *Connection via createConnection(). This means pointer equality is a
	// reliable proxy for "nothing changed" -- no field-by-field comparison needed.
	added := make([]*Connection, 0, len(newConnectionsByURL))
	removed := make([]*Connection, 0, len(currentConnectionsByURL))
	unchanged := make([]*Connection, 0, len(currentConnectionsByURL))

	// Build final connection list (mix of reused old and new objects)
	finalConnectionsByURL := make(map[string]*Connection, len(newConnectionsByURL))

	for url, newConn := range newConnectionsByURL {
		oldConn, existed := currentConnectionsByURL[url]
		if !existed {
			// Brand new URL -- node joined the cluster
			added = append(added, newConn)
			finalConnectionsByURL[url] = newConn
			continue
		}

		if oldConn == newConn {
			// Same pointer -- nodeDiscovery confirmed identity match
			unchanged = append(unchanged, newConn)
			finalConnectionsByURL[url] = newConn
			continue
		}

		// Different pointer for same URL -- nodeDiscovery determined the node
		// was replaced (different ID, Name, or Roles) and created a new
		// *Connection. Treat as remove+add so policies re-evaluate membership.
		removed = append(removed, oldConn)
		added = append(added, newConn)
		finalConnectionsByURL[url] = newConn
	}

	// Find removed connections (existed before but not in new discovery)
	for url, oldConn := range currentConnectionsByURL {
		if _, exists := newConnectionsByURL[url]; !exists {
			removed = append(removed, oldConn)
			Debug().Str("conn", url).Strs("roles", oldConn.Roles.toSlice()).Msg("Discovery: Connection removed from cluster")
		}
	}
	removed = append(removed, duplicates...)

	// Build final ready/dead lists from the connection objects chosen for use
	// (mix of reused old objects and new objects).
	//
	// When reusing an old Connection object that has deadSince set, compare it
	// against healthCheckedAt to determine which information is newer:
	//   - deadSince < healthCheckedAt -> dead state is stale, health check is newer -> resurrect
	//   - deadSince >= healthCheckedAt -> dead state set concurrently/after health check -> keep dead
	// When healthCheckedAt is zero (cold start), there are no old connections to reuse,
	// so the comparison is moot.
	readyURLs := make(map[string]struct{}, len(readyConnections))
	for _, conn := range readyConnections {
		readyURLs[conn.URL.String()] = struct{}{}
	}

	finalReady := make([]*Connection, 0, len(finalConnectionsByURL))
	finalDead := make([]*Connection, 0, len(finalConnectionsByURL))

	for url, conn := range finalConnectionsByURL {
		if _, isReady := readyURLs[url]; isReady {
			conn.mu.Lock()
			deadSince := conn.loadDeadSince()
			stale := !deadSince.IsZero() && !healthCheckedAt.IsZero() && deadSince.Before(healthCheckedAt)
			switch {
			case stale:
				// Dead state predates the health check -- resurrect.
				conn.storeDeadSince(time.Time{})
				conn.mu.Unlock()
				conn.failures.Store(0)
			case !deadSince.IsZero():
				// Dead state is concurrent or newer -- keep dead.
				conn.mu.Unlock()
				finalDead = append(finalDead, conn)
				continue
			default:
				conn.mu.Unlock()
			}
			finalReady = append(finalReady, conn)
		} else {
			finalDead = append(finalDead, conn)
		}
	}

	// Compute GCD-normalized weights from allocatedProcessors before connections
	// are added to pools. This must happen before the pool swap so that the
	// duplicate-pointer insertion (appendToReadyActiveWithLock) uses the correct
	// weight for each connection.
	allFinal := make([]*Connection, 0, len(finalReady)+len(finalDead))
	allFinal = append(allFinal, finalReady...)
	allFinal = append(allFinal, finalDead...)
	computeWeights(allFinal)

	// Dynamically recalculate capacity model from discovered hardware.
	// Use the minimum allocatedProcessors across all nodes with known values --
	// the smallest node is the bottleneck for per-server rate limits.
	tr.recalculateCapacityModel(allFinal)

	// Atomically swap the connection pool under tr.mu, then release the lock
	// before notifying the router and observers. This avoids holding tr.mu (W)
	// while router policies acquire pool-level locks (the lock ordering that
	// caused the deadlock: tr.mu(W) -> pool.mu(W) vs pool.mu(R) in the request path).
	tr.mu.Lock()

	totalFinalNodes := len(finalReady) + len(finalDead)
	var newConnectionPool ConnectionPool
	if totalFinalNodes == 1 {
		newConnectionPool = tr.createOrUpdateSingleNodePool(finalReady, finalDead)
	} else {
		newConnectionPool = tr.createOrUpdateMultiNodePoolWithLock(finalReady, finalDead)
	}

	tr.mu.connectionPool = newConnectionPool

	// Set up health check function and observer for pools that support it
	if pool, ok := tr.mu.connectionPool.(*multiServerPool); ok {
		pool.mu.Lock()
		pool.mu.healthCheck = tr.DefaultHealthCheck
		if tr.router != nil {
			pool.mu.onResurrected = tr.syncRouterAfterResurrect
		}
		pool.mu.Unlock()
		if obs := tr.observer.Load(); obs != nil {
			pool.observer.Store(obs)
		}
	}

	tr.mu.Unlock()

	// Schedule resurrection for dead connections so they get health-checked
	// (which clears lcNeedsHardware and populates allocatedProcessors) and
	// promoted to active through the standard resurrection path.
	if pool, ok := newConnectionPool.(*multiServerPool); ok && len(finalDead) > 0 {
		for _, conn := range finalDead {
			pool.scheduleResurrect(ctx, conn)
		}
	}

	// A singleServerPool has no resurrection, so its node is health-checked here
	// when it was never proven reachable; until then the pool serves nothing and
	// every request goes through the seed fallback.
	if pool, ok := newConnectionPool.(*singleServerPool); ok {
		tr.probeUnprovenConnection(pool.connection)
	}

	// Schedule RTT probes for reused connections that have no RTT measurements.
	// This handles connections reused by nodeDiscovery() that were never health-checked,
	// which would otherwise leave rttRing at rttBucketUnknown and break connection scoring.
	if pool, ok := newConnectionPool.(*multiServerPool); ok {
		pool.mu.RLock()
		hc := pool.mu.healthCheck
		pool.mu.RUnlock()
		for _, conn := range finalReady {
			if conn.rttRing != nil && conn.rttRing.medianBucket().IsUnknown() && hc != nil {
				go pool.scheduleRTTProbe(conn) //nolint:contextcheck // scheduleRTTProbe uses pool's long-lived context.
			}
		}
	}

	// Notify router outside tr.mu -- router.DiscoveryUpdate may acquire pool-level
	// locks via RolePolicy.discoveryUpdateAdd/enforceActiveCapWithLock. Holding tr.mu
	// here would create the lock inversion: tr.mu(W) -> pool.mu(W).
	// tr.router is immutable after construction, so no lock is needed to read it.
	if tr.router != nil {
		// Pass calculated diffs to router so policies don't have to recalculate
		if err := tr.router.DiscoveryUpdate(added, removed, unchanged); err != nil {
			// Continue - don't fail discovery due to router errors
			_ = err
		}
	}

	// Notify observer of discovery changes (observer is atomic, safe without tr.mu)
	if obs := observerFromAtomic(&tr.observer); obs != nil {
		// Compute lifecycle-bit counts from local slices (no pool lock held).
		var discoveryCounts lifecycleCounts
		for _, conn := range finalReady {
			lc := conn.loadConnState().lifecycle()
			switch {
			case lc.has(lcActive):
				discoveryCounts.active++
			case lc.has(lcStandby):
				discoveryCounts.standby++
			default:
				discoveryCounts.dead++
			}
		}
		discoveryCounts.dead += len(finalDead)

		for _, conn := range added {
			obs.OnDiscoveryAdd(newConnectionEvent("allConns", conn, discoveryCounts))
		}
		for _, conn := range removed {
			obs.OnDiscoveryRemove(newConnectionEvent("allConns", conn, discoveryCounts))
		}
		for _, conn := range unchanged {
			obs.OnDiscoveryUnchanged(newConnectionEvent("allConns", conn, discoveryCounts))
		}
	}

	return nil
}

// gcd returns the greatest common divisor of two positive integers using the
// Euclidean algorithm. Both arguments must be positive.
func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// computeWeights sets each connection's weight based on its allocatedProcessors
// value, normalized by the GCD of all known core counts. Connections with unknown
// core counts (allocatedProcessors == 0) get weight 1.
//
// Examples:
//
//	Cores [8, 16]          -> GCD=8  -> weights [1, 2]
//	Cores [8, 16, 24]      -> GCD=8  -> weights [1, 2, 3]
//	Cores [8, 16, 32, 40]  -> GCD=8  -> weights [1, 2, 4, 5]
//	Cores [24, 32, 40]     -> GCD=8  -> weights [3, 4, 5]
//	Cores [8, 8, 8]        -> GCD=8  -> weights [1, 1, 1]  (homogeneous)
//
// If no connections have known core counts, all weights remain at their current
// value (typically 1 from initialization).
func computeWeights(conns []*Connection) {
	// Collect all known core counts.
	d := 0
	for _, c := range conns {
		if ap := c.loadAllocatedProcessors(); ap > 0 {
			if d == 0 {
				d = ap
			} else {
				d = gcd(d, ap)
			}
		}
	}

	if d == 0 {
		// No connections have known core counts -- leave weights unchanged.
		return
	}

	for _, c := range conns {
		if ap := c.loadAllocatedProcessors(); ap > 0 {
			c.weight.Store(int32(min(ap/d, math.MaxInt32))) //nolint:gosec // core count ratio always fits
		} else {
			c.weight.Store(1)
		}
	}
}

// recalculateCapacityModel updates the client's internal capacity model fields
// based on discovered hardware info. Uses the minimum allocatedProcessors across
// all nodes (the bottleneck) to derive serverMaxNewConnsPerSec, clientsPerServer,
// and healthCheckRate. Skips recalculation if no nodes have known core counts.
func (tr *Transport) recalculateCapacityModel(conns []*Connection) {
	minCores := 0
	for _, conn := range conns {
		if ap := conn.loadAllocatedProcessors(); ap > 0 {
			if minCores == 0 || ap < minCores {
				minCores = ap
			}
		}
	}

	if minCores == 0 {
		// No nodes have known core counts -- keep current defaults.
		return
	}

	tr.mu.Lock()
	tr.serverMaxNewConnsPerSec = float64(minCores) * serverMaxNewConnsPerSecMultiplier
	tr.clientsPerServer = float64(minCores)
	tr.healthCheckRate = float64(minCores) * healthCheckRateMultiplier
	tr.mu.Unlock()
}

// findConnectionByURL attempts to find a connection in the pool by URL.
// This helper extracts connections from different pool types to get their role information.
func (tr *Transport) findConnectionByURL(pool ConnectionPool, url string) *Connection {
	switch p := pool.(type) {
	case *singleServerPool:
		if p.connection != nil && p.connection.URL.String() == url {
			return p.connection
		}
	case *multiServerPool:
		// Check both ready and dead lists
		p.RLock()
		defer p.RUnlock()

		for _, conn := range p.mu.ready {
			if conn.URL.String() == url {
				return conn
			}
		}
		for _, conn := range p.mu.dead {
			if conn.URL.String() == url {
				return conn
			}
		}
	}

	return nil
}

// probeUnprovenConnection health-checks conn in the background when it is
// neither a seed nor proven reachable, one check at a time. A check that
// succeeds marks it lcViable, after which a pool may serve it.
//
// The check outlives the discovery that starts it, so it runs on the
// transport's context: Close stops it, the caller's context does not.
func (tr *Transport) probeUnprovenConnection(conn *Connection) {
	if conn == nil || conn.availableForRouting() {
		return
	}

	conn.mu.Lock()
	if !conn.mu.checkStartedAt.IsZero() {
		conn.mu.Unlock()
		return
	}
	conn.mu.checkStartedAt = time.Now().UTC()
	conn.setLifecycleBit(lcHealthChecking) //nolint:errcheck // lock held; only errLifecycleNoop possible
	conn.mu.Unlock()

	go func() {
		defer func() {
			conn.mu.Lock()
			conn.mu.checkStartedAt = time.Time{}
			conn.clearLifecycleBit(lcHealthChecking) //nolint:errcheck // lock held; only errLifecycleNoop possible
			conn.mu.Unlock()
		}()

		if !tr.healthCheckWithRetries(tr.ctx, conn, tr.discoveryHealthCheckRetries) {
			Debug().Str("conn", conn.URLString).Msg("probeUnprovenConnection: node not reachable; requests stay on the seed fallback")
		}
	}()
}

// createOrUpdateSingleNodePool handles single-node connection pool creation/updates.
// Caller must hold tr.mu.Lock().
func (tr *Transport) createOrUpdateSingleNodePool(readyConnections, deadConnections []*Connection) ConnectionPool {
	// Single node - check if demotion from multiServerPool is needed
	if _, isStatusPool := tr.mu.connectionPool.(*multiServerPool); isStatusPool {
		// Demote from multi-node to single-node pool
		return tr.demoteConnectionPoolWithLock()
	}

	// Create or update single connection pool
	var connection *Connection
	if len(readyConnections) == 1 {
		connection = readyConnections[0]
	} else if len(deadConnections) == 1 {
		connection = deadConnections[0]
	}

	// Preserve metrics from existing single connection pool
	var metrics *metrics
	if existingSinglePool, ok := tr.mu.connectionPool.(*singleServerPool); ok {
		metrics = existingSinglePool.metrics
	}

	return newSingleServerPool(connection, metrics)
}

// createOrUpdateMultiNodePoolWithLock handles multi-node connection pool creation/updates.
// Caller must hold tr.mu.Lock().
func (tr *Transport) createOrUpdateMultiNodePoolWithLock(readyConnections, deadConnections []*Connection) ConnectionPool {
	// Multi-node - check if promotion from singleServerPool is needed
	if _, isSinglePool := tr.mu.connectionPool.(*singleServerPool); isSinglePool {
		// Promote from single-node to multi-node pool
		return tr.promoteConnectionPoolWithLock(readyConnections, deadConnections)
	}

	// allConns is the bookkeeping inventory of every discovered connection,
	// including dedicated cluster managers. Discovery reuses connections by
	// scanning allConns (findConnectionByURL) and evicts them via the removed
	// diff computed against allConns. Query traffic is kept off dedicated
	// cluster managers at the routing-policy layer (see RoundRobinPolicy).
	allReadyConns := make([]*Connection, 0, len(readyConnections))
	allDeadConns := make([]*Connection, 0, len(deadConnections))

	allReadyConns = append(allReadyConns, readyConnections...)
	allDeadConns = append(allDeadConns, deadConnections...)

	// Shuffle connections for load distribution unless disabled
	if !tr.skipConnectionShuffle && len(allReadyConns) > 1 {
		//nolint:gosec // G404: load distribution, not security
		rand.Shuffle(len(allReadyConns), func(i, j int) {
			allReadyConns[i], allReadyConns[j] = allReadyConns[j], allReadyConns[i]
		})
	}

	// Reuse the existing multiServerPool when possible. Updating in-place
	// preserves the pool pointer that resurrection goroutines captured via
	// scheduleResurrect's `cp` parameter. If we created a new pool, those
	// goroutines would find their connection absent from the old pool's
	// dead list (stillInPool check) and exit, orphaning the connection
	// with no health check goroutine.
	var allConnsPool *multiServerPool
	if existingMultiPool, ok := tr.mu.connectionPool.(*multiServerPool); ok {
		allConnsPool = existingMultiPool

		allConnsPool.mu.Lock()
		allConnsPool.mu.ready = allReadyConns
		allConnsPool.mu.dead = nil
		allConnsPool.mu.members = make(map[*Connection]struct{}, max(len(allReadyConns)+len(allDeadConns), defaultMembersCapacity))
		for _, conn := range allReadyConns {
			allConnsPool.mu.members[conn] = struct{}{}
		}
		for _, conn := range allDeadConns {
			allConnsPool.mu.members[conn] = struct{}{}
			allConnsPool.appendToDeadWithLock(conn)
		}
		allConnsPool.mu.Unlock()
	} else {
		allConnsPool = tr.newMultiServerPoolFromClientWithLock("allConns", nil)
		allConnsPool.mu.ready = allReadyConns
		allConnsPool.mu.members = make(map[*Connection]struct{}, max(len(allReadyConns)+len(allDeadConns), defaultMembersCapacity))
		for _, conn := range allReadyConns {
			allConnsPool.mu.members[conn] = struct{}{}
		}
		for _, conn := range allDeadConns {
			allConnsPool.mu.members[conn] = struct{}{}
			allConnsPool.appendToDeadWithLock(conn)
		}
	}

	// Recalculate warmup parameters and partition the ready list under the pool
	// write lock. recalculateWarmupParamsWithLock writes mu.activeListCap/warmupRounds/
	// warmupSkipCount, getWarmupParamsWithLock reads them, and the final assignment sets
	// mu.activeCount -- all mu-guarded fields that resurrectWithLock also touches
	// under pool.mu. Holding the lock across the whole section serializes it
	// against resurrection (tr.mu, held by the caller, only serializes it against
	// metrics.snapshot). Per-connection conn.mu is taken inside the loop, matching
	// the pool.mu -> conn.mu ordering used by deferredStandbyPromotion.
	allConnsPool.mu.Lock()

	// Recalculate activeListCap and warmup parameters for the allConns pool before
	// partitioning so startWarmup calls use the correctly-scaled values.
	allConnsPool.recalculateWarmupParamsWithLock(len(allReadyConns) + len(allDeadConns))

	// Partition ready connections by their current lifecycle state.
	// Reused connections (unchanged in discovery) may already be in standby
	// in policy pools via the shared Connection.state atomic. Forcing them all
	// to lcActive would clobber the state that policy pools depend on, causing
	// Next() to evict "externally-demoted" connections from the wrong partition.
	//
	// Instead, read each connection's current state and partition accordingly:
	//   - lcActive (or warming) -> active partition (no state mutation)
	//   - lcStandby (with or without lcNeedsWarmup) -> standby partition (no state mutation)
	//   - lcDead -> newly discovered connection (createConnection initializes to
	//     lcDead). Transition to lcActive with warmup so the connection ramps up
	//     traffic gradually.
	activeCount := 0
	for i, conn := range allReadyConns {
		lc := conn.loadConnState().lifecycle()
		switch {
		case lc.has(lcActive):
			// Already active (possibly warming) -- keep in active partition.
			if i != activeCount {
				allReadyConns[i], allReadyConns[activeCount] = allReadyConns[activeCount], allReadyConns[i]
			}
			activeCount++
		case lc.has(lcStandby):
			// Standby in a policy pool -- leave past activeCount boundary.
		default:
			// New connection (lcDead from createConnection) or unexpected state.
			// Transition to active with warmup for gradual traffic ramp-up.
			conn.mu.Lock()
			conn.casLifecycle(conn.loadConnState(), 0, lcActive, lcUnknown|lcStandby) //nolint:errcheck // lock held; only errLifecycleNoop possible
			conn.mu.Unlock()
			rounds, skip := allConnsPool.getWarmupParamsWithLock()
			conn.startWarmup(rounds, skip)
			if i != activeCount {
				allReadyConns[i], allReadyConns[activeCount] = allReadyConns[activeCount], allReadyConns[i]
			}
			activeCount++
		}
	}
	allConnsPool.mu.activeCount = activeCount
	allConnsPool.mu.Unlock()

	// NOTE: enforceActiveCapWithLock() is intentionally NOT called here.
	// The allConns pool is a transport-level container for discovery bookkeeping.
	// Cap enforcement is owned by the policy pools (RoundRobinPolicy, RolePolicy),
	// which manage their own active/standby partitions via DiscoveryUpdate.
	// Calling enforceActiveCapWithLock on the allConns pool would mutate the shared
	// Connection.state atomics (setting lcStandby + clearing warmup), clobbering
	// the warmup progress that policy pools are tracking. This caused connections
	// to never finish warmup when the discovery interval was shorter than the
	// warmup duration.

	return allConnsPool
}

// withRequestTimeout bounds ctx by RequestTimeout when one is set. The
// returned cancel is never nil, so callers can always defer it.
func (tr *Transport) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if tr.requestTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, tr.requestTimeout)
}

func (tr *Transport) getNodesInfo(ctx context.Context) ([]nodeInfo, error) {
	scheme := tr.urls[0].Scheme

	env, conn, err := tr.fetchNodesInfo(ctx)
	if err != nil {
		return nil, err
	}

	// Parse the "_nodes" metadata header. Every /_nodes/* response includes
	// this envelope with total/successful/failed counts from the internal
	// transport fan-out. When nodes time out or error during the fan-out,
	// they appear in "failed" and their entries are absent from "nodes".
	//
	// The metadata is present in all OpenSearch versions (forked from ES 7.10)
	// and Elasticsearch >= 2.0. If absent (pre-2.0 ES or a stripping proxy),
	// skip the check and fall through to the nodes map.
	var nodesMeta _NodesMeta
	var hasNodesMeta bool
	if raw, ok := env["_nodes"]; ok {
		if err := json.Unmarshal(raw, &nodesMeta); err != nil {
			return nil, fmt.Errorf("discovery: parse _nodes metadata: %w", err)
		}
		hasNodesMeta = true
	}

	if hasNodesMeta && nodesMeta.Successful == 0 {
		failuresJSON := nodesMeta.formatFailures()
		Debug().
			Int("total", nodesMeta.Total).
			Int("successful", nodesMeta.Successful).
			Int("failed", nodesMeta.Failed).
			Str("failures", failuresJSON).
			Msg("Discovery: no successful nodes in _nodes response; retaining current pool")
		return nil, fmt.Errorf("discovery: total=%d successful=%d failed=%d failures=%s: %w",
			nodesMeta.Total, nodesMeta.Successful, nodesMeta.Failed, failuresJSON, errDiscoveryEmpty)
	}

	var nodes map[string]nodeInfo
	if err := json.Unmarshal(env["nodes"], &nodes); err != nil {
		return nil, err
	}

	// Fallback for servers that don't return _nodes metadata (ElasticSearch or OpenSearch < 2.0):
	// use the nodes map length as a last-resort empty-response guard.
	if !hasNodesMeta && len(nodes) == 0 {
		Debug().Msg("Discovery: no _nodes metadata and zero nodes returned; retaining current pool")
		return nil, fmt.Errorf("discovery: %w", errDiscoveryEmpty)
	}

	if hasNodesMeta && nodesMeta.Failed > 0 {
		failuresJSON := nodesMeta.formatFailures()
		Debug().
			Int("total", nodesMeta.Total).
			Int("successful", nodesMeta.Successful).
			Int("failed", nodesMeta.Failed).
			Str("failures", failuresJSON).
			Msg("Discovery: partial failure in _nodes response")
	}

	out := make([]nodeInfo, 0, len(nodes))

	// Compute default URLs for all nodes (sequential, cheap string parsing).
	pending := make([]discoveryPendingNode, 0, len(nodes))
	for id, node := range nodes {
		node.ID = id
		u := tr.getNodeURL(node, scheme)
		pending = append(pending, discoveryPendingNode{node: node, defaultURL: u})
	}

	switch {
	case tr.addressResolverRunner != nil:
		// Custom runner: wraps the per-node resolver with metrics, delegates
		// concurrency and failure policy to the user-supplied runner.
		resolved, err := tr.runAddressResolverRunner(ctx, pending)
		if err != nil {
			return nil, err
		}
		out = append(out, resolved...)
	case tr.addressResolver != nil:
		// Built-in handler: semaphore-bounded parallel fan-out with partial
		// failure tolerance.
		resolved, err := tr.resolveDiscoveredNodes(ctx, pending)
		if err != nil {
			return nil, err
		}
		out = append(out, resolved...)
	default:
		// Fast path: no resolver, assign default URLs directly.
		for _, p := range pending {
			p.node.url = p.defaultURL
			out = append(out, p.node)
		}
	}

	// Report connection success to the pool.
	tr.mu.RLock()
	pool := tr.mu.connectionPool
	tr.mu.RUnlock()
	if pool != nil {
		pool.OnSuccess(conn)
	}

	return out, nil
}

// fetchNodesInfo sends the /_nodes/http request and decodes its envelope.
// RequestTimeout bounds the request through reading and draining the body;
// address resolution in getNodesInfo runs under the caller's context.
func (tr *Transport) fetchNodesInfo(ctx context.Context) (map[string]json.RawMessage, *Connection, error) {
	ctx, cancel := tr.withRequestTimeout(ctx)
	defer cancel()

	nodesPath, err := ospath.NodesInfoPath{Metric: []string{"http"}}.Build()
	if err != nil {
		return nil, nil, fmt.Errorf("building nodes info path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nodesPath, nil)
	if err != nil {
		return nil, nil, err
	}

	conn, err := getConnectionFromPool(tr, req)
	if err != nil && errors.Is(err, ErrNoConnections) && tr.seedFallbackPool != nil {
		conn, err = tr.seedFallbackPool.Next()
	}
	if err != nil {
		return nil, nil, err
	}

	if err = tr.prepareInternalRequest(conn.URL, req, nil); err != nil {
		return nil, nil, err
	}

	res, err := tr.transport.RoundTrip(req)
	if err != nil {
		// Report connection failure to the pool.
		tr.mu.RLock()
		pool := tr.mu.connectionPool
		tr.mu.RUnlock()
		if pool != nil {
			if poolErr := pool.OnFailure(conn); poolErr != nil {
				Debug().Err(poolErr).Msg("Failed to mark connection as failed")
			}
		}
		return nil, nil, err
	}

	if res.Body == nil {
		return nil, nil, fmt.Errorf("unexpected empty body")
	}
	// Drain on close: raw RoundTrip path, and the success path uses json.Decode
	// below, which stops at the end of the JSON value without consuming trailing
	// bytes; a plain Close would then defeat keep-alive. Deferred after cancel,
	// so the drain runs while the request context is still live.
	defer func() {
		//nolint:errcheck // best-effort drain before close on a cleanup path
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}()

	if res.StatusCode > http.StatusOK {
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return nil, nil, fmt.Errorf("server error: %s: %w", res.Status, err)
		}
		return nil, nil, fmt.Errorf("server error: %s: %s", res.Status, body)
	}

	var env map[string]json.RawMessage
	if err := json.NewDecoder(res.Body).Decode(&env); err != nil {
		return nil, nil, err
	}

	return env, conn, nil
}

// discoveryPendingNode pairs a discovered nodeInfo with its default URL
// (computed by getNodeURL from the server's publish_address).
type discoveryPendingNode struct {
	node       nodeInfo
	defaultURL *url.URL
}

// resolvedNode holds the result of a single AddressResolverFunc invocation.
type resolvedNode struct {
	node nodeInfo
	err  error // non-nil when the resolver returned an error
}

// resolveDiscoveredNodes is the built-in resolution handler. It invokes the
// configured AddressResolverFunc for each discovered node, bounded by
// maxAddressResolvers concurrency.
//
// Protocol: partial failures are tolerated — nodes whose resolver returned
// (nil, error) are dropped, but all other nodes are kept. Only when every
// node fails (zero usable results) does this method return an error
// (errors.Join of all resolver errors). This protocol is specific to the
// built-in handler; a future abstraction could let users control partial
// failure behavior.
func (tr *Transport) resolveDiscoveredNodes(ctx context.Context, pending []discoveryPendingNode) ([]nodeInfo, error) {
	results := make([]resolvedNode, len(pending))

	var sem *semaphore.Weighted
	switch {
	case tr.maxAddressResolvers == 0:
		sem = semaphore.NewWeighted(int64(min(len(pending), runtime.GOMAXPROCS(0))))
	case tr.maxAddressResolvers > 0:
		sem = semaphore.NewWeighted(int64(tr.maxAddressResolvers))
	default:
		// <0: unlimited, no semaphore
	}

	obs := observerFromAtomic(&tr.observer)

	var wg sync.WaitGroup
	for i, p := range pending {
		if sem != nil {
			// If the context is cancelled, Acquire returns an error. In that
			// case we stop launching new goroutines and let already-running
			// ones finish naturally via the WaitGroup.
			if err := sem.Acquire(ctx, 1); err != nil {
				break
			}
		}
		wg.Go(func() {
			if sem != nil {
				defer sem.Release(1)
			}

			if tr.metrics != nil {
				tr.metrics.addressResolverCalls.Add(1)
			}

			info := NodeInfo{
				ID:             p.node.ID,
				Name:           p.node.Name,
				Roles:          p.node.Roles,
				Attributes:     p.node.Attributes,
				PublishAddress: p.node.HTTP.PublishAddress,
				URL:            p.defaultURL,
			}

			resolved, err := tr.addressResolver(ctx, info)
			if err != nil {
				if tr.metrics != nil {
					tr.metrics.addressResolverErrors.Add(1)
				}
				Debug().
					Str("node", p.node.Name).
					Stringer("conn", p.defaultURL).
					Err(err).
					Msg("AddressResolver error for node")
			}

			// Protocol: nil URL means skip adding this node to the client;
			// non-nil URL is used even when an error is also returned.
			if resolved == nil && err != nil {
				results[i] = resolvedNode{err: err}
				return
			}

			node := p.node
			node.url = tr.applyRewrite(&node, p.defaultURL, resolved, obs)
			results[i] = resolvedNode{node: node}
		})
	}
	wg.Wait()

	// Collect successful results. If all nodes failed, return a combined error.
	out := make([]nodeInfo, 0, len(results))
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		if r.node.url != nil {
			out = append(out, r.node)
		}
	}

	if len(out) == 0 && len(errs) > 0 {
		return nil, fmt.Errorf("%w: %w", ErrAllResolversFailed, errors.Join(errs...))
	}

	if len(out) == 0 && len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, ErrAllResolversFailed
	}

	return out, nil
}

// applyRewrite checks whether resolved differs from defaultURL and, when it
// does, marks the node as rewritten, increments the rewrite metric, and fires
// the OnAddressRewrite observer event. Returns the URL to use for the node.
//
// A non-nil resolved URL with an empty Scheme or Host is treated as a
// resolver error: the default URL is kept, the error counter is incremented,
// and a debug log is emitted. Validating here surfaces the misuse at
// resolver time rather than letting a malformed URL flow into the connection
// pool and fail later as a confusing HTTP error.
func (tr *Transport) applyRewrite(node *nodeInfo, defaultURL, resolved *url.URL, obs ConnectionObserver) *url.URL {
	if resolved == nil || resolved.String() == defaultURL.String() {
		return defaultURL
	}

	if resolved.Scheme == "" || resolved.Host == "" {
		if tr.metrics != nil {
			tr.metrics.addressResolverErrors.Add(1)
		}
		Debug().
			Str("node", node.Name).
			Str("scheme", resolved.Scheme).
			Str("host", resolved.Host).
			Stringer("conn", defaultURL).
			Msg("AddressResolver returned malformed URL for node; keeping default")
		return defaultURL
	}

	node.rewritten = true

	if tr.metrics != nil {
		tr.metrics.addressResolverRewrites.Add(1)
	}

	if obs != nil {
		// Clone Roles so an observer that retains the event sees a stable
		// copy -- matches ConnectionEvent's c.Roles.toSlice() behavior.
		obs.OnAddressRewrite(AddressRewriteEvent{
			ID:           node.ID,
			Name:         node.Name,
			Roles:        slices.Clone(node.Roles),
			OriginalURL:  defaultURL.String(),
			RewrittenURL: resolved.String(),
			Timestamp:    time.Now().UTC(),
		})
	}

	return resolved
}

// newInstrumentedResolver wraps an AddressResolverFunc with metrics
// instrumentation. Each invocation increments addressResolverCalls, and
// non-nil errors increment addressResolverErrors and emit a debug log.
// Returns nil when resolve is nil.
func newInstrumentedResolver(resolve AddressResolverFunc, m *metrics) AddressResolverFunc {
	if resolve == nil {
		return nil
	}
	return func(ctx context.Context, node NodeInfo) (*url.URL, error) {
		if m != nil {
			m.addressResolverCalls.Add(1)
		}
		u, err := resolve(ctx, node)
		if err != nil {
			if m != nil {
				m.addressResolverErrors.Add(1)
			}
			Debug().
				Str("node", node.Name).
				Stringer("conn", node.URL).
				Err(err).
				Msg("AddressResolver error for node")
		}
		return u, err
	}
}

// runAddressResolverRunner bridges the internal discovery types and the
// exported AddressResolverRunnerFunc. It builds []NodeInfo from the pending
// nodes, wraps the per-node AddressResolverFunc with metrics instrumentation,
// invokes the runner, then converts results back to []nodeInfo while handling
// rewrite detection, metrics, and observer events.
func (tr *Transport) runAddressResolverRunner(ctx context.Context, pending []discoveryPendingNode) ([]nodeInfo, error) {
	nodeInfos := make([]NodeInfo, len(pending))
	byID := make(map[string]discoveryPendingNode, len(pending))
	for i, p := range pending {
		nodeInfos[i] = NodeInfo{
			ID:             p.node.ID,
			Name:           p.node.Name,
			Roles:          p.node.Roles,
			Attributes:     p.node.Attributes,
			PublishAddress: p.node.HTTP.PublishAddress,
			URL:            p.defaultURL,
		}
		byID[p.node.ID] = p
	}

	// Wrap the user's per-node resolver with metrics instrumentation so
	// that call and error counters fire on every invocation regardless of
	// how the runner orchestrates calls.
	instrumentedResolver := newInstrumentedResolver(tr.addressResolver, tr.metrics)

	results, err := tr.addressResolverRunner(ctx, nodeInfos, instrumentedResolver)
	if err != nil {
		return nil, fmt.Errorf("address resolver runner: %w", err)
	}

	obs := observerFromAtomic(&tr.observer)

	// Dedupe by node ID. The built-in path is positional (results[i] for
	// each pending[i]) so it can't double-emit a node, but a runner is
	// free to return the same Node.ID twice -- which would enroll two
	// *Connection objects for one node into the pool. Take the first
	// non-nil URL per ID and drop the rest.
	out := make([]nodeInfo, 0, len(results))
	seen := make(map[string]struct{}, len(results))
	for _, ra := range results {
		if ra.URL == nil {
			continue
		}

		p, ok := byID[ra.Node.ID]
		if !ok {
			continue
		}

		if _, dup := seen[ra.Node.ID]; dup {
			Debug().
				Str("node", ra.Node.Name).
				Str("node_id", ra.Node.ID).
				Msg("AddressResolverRunner returned duplicate node ID; keeping first")
			continue
		}
		seen[ra.Node.ID] = struct{}{}

		node := p.node
		node.url = tr.applyRewrite(&node, p.defaultURL, ra.URL, obs)
		out = append(out, node)
	}

	if len(out) == 0 && len(pending) > 0 {
		return nil, ErrAllResolversFailed
	}

	return out, nil
}

func (tr *Transport) getNodeURL(node nodeInfo, scheme string) *url.URL {
	var (
		host string
		port string
		err  error

		addrs = strings.Split(node.HTTP.PublishAddress, "/")
		ports = strings.Split(node.HTTP.PublishAddress, ":")
	)

	if len(addrs) > 1 {
		host = addrs[0]
	} else {
		host, _, err = net.SplitHostPort(addrs[0])
		if err != nil {
			host = strings.Split(addrs[0], ":")[0]
		}
	}
	port = ports[len(ports)-1]
	u := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(host, port),
	}

	return u
}

// ---------------------------------------------------------------------------
// Discovery loop
// ---------------------------------------------------------------------------

// discoveryLoop is a single goroutine that owns both node discovery and
// catalog (/_cat/shards) refresh. It wakes at the sooner of:
//
//   - nextNodes: periodic full discovery (default discoverNodesInterval, 30s)
//   - nextCat:   catalog-only refresh (set by jittered follow-up after
//     discovery, or when the request path signals stale shard data)
//
// After each full node discovery, a jittered catalog follow-up is scheduled.
// The follow-up fires in [0, catRefreshTimeout], giving requests time to
// create index cache entries via getOrCreate so the refresh can merge shard
// placement into them. Jitter avoids thundering herd when many clients
// start simultaneously.
//
// Catalog entry lifecycle (see indexCache):
//   - Created lazily by getOrCreate on first request per index.
//   - Shard data merged by updateFromDiscovery each refresh.
//   - Stale shard data cleared when an index disappears from
//     /_cat/shards (shardNodeCount zeroed, shardNodeNames nilled).
//   - Idle entries (decay counter < 1 for > idleEvictionTTL,
//     default 90m) are evicted entirely.
//   - sync.Map compacted when live count falls to 50% of the
//     high-water mark, reclaiming internal hash table memory.
//
// The request path signals stale catalog data via requestCatRefresh
// (atomic flag, zero contention). The loop picks up the flag on its
// next wake and schedules a cat refresh after minCatRefreshInterval.
//
// A "refresh now" request (requestDiscoveryNow) is also supported:
// it sets a separate atomic flag that causes the loop to run a full
// node + catalog discovery on its next wake, then resets the interval.
func (tr *Transport) discoveryLoop() {
	nextNodes := time.Now().Add(tr.discoverNodesInterval)
	var nextCat time.Time // zero = nothing scheduled

	timer := time.NewTimer(tr.discoverNodesInterval)
	defer timer.Stop()

	for {
		select {
		case <-tr.ctx.Done():
			return
		case <-timer.C:
		}

		now := time.Now()

		// Pick up request-path signal: "shard catalog may be stale."
		if tr.catRefreshNeeded.Swap(false) && nextCat.IsZero() {
			nextCat = now.Add(minCatRefreshInterval)
		}

		// Pick up "discover now" signal (e.g., large topology change).
		if tr.discoveryNeeded.Swap(false) {
			nextNodes = now // run immediately on this iteration
		}

		switch {
		case !now.Before(nextNodes):
			// Full node + shard discovery.
			tr.tryDiscoverNodes(tr.ctx) //nolint:errcheck // errors logged inside

			nextNodes = time.Now().Add(tr.discoverNodesInterval)
			nextCat = time.Time{}

			// Jittered follow-up for cold-start cache entries.
			if tr.router != nil {
				//nolint:gosec // jitter; cryptographic randomness not needed
				jitter := time.Duration(rand.Int64N(int64(catRefreshTimeout)))
				nextCat = time.Now().Add(jitter)
			}

		case !nextCat.IsZero() && !now.Before(nextCat):
			// Cat-only refresh (no /_nodes call, no topology changes).
			if tr.router != nil {
				ctx, cancel := context.WithTimeout(tr.ctx, catRefreshTimeout)
				tr.fetchAndUpdateShardPlacement(ctx)
				cancel()
			}
			nextCat = time.Time{}
		}

		// Compute next wake-up.
		wakeAt := nextNodes
		if !nextCat.IsZero() && nextCat.Before(wakeAt) {
			wakeAt = nextCat
		}

		// If another signal arrived while we were working, poll sooner.
		if tr.catRefreshNeeded.Load() || tr.discoveryNeeded.Load() {
			earliest := time.Now().Add(minCatRefreshInterval)
			if earliest.Before(wakeAt) {
				wakeAt = earliest
			}
		}

		delay := time.Until(wakeAt)
		if delay <= 0 {
			delay = time.Millisecond
		}
		timer.Reset(delay)
	}
}

// resetDeadConnViability clears the viability mark on any discovered connection
// that has been continuously dead longer than verifyDeadAfter, so a node that
// never recovers stops being blindly served as a last-resort zombie (see
// Connection.availableForRouting and the lcViable const). Seed connections are
// exempt -- they are always available regardless of this bit.
//
// No-op when verifyDeadAfter <= 0 (the feature is disabled). Enumerates the
// allConns pool; policy pools share the same *Connection pointers, so clearing
// the bit once via CAS is visible everywhere.
func (tr *Transport) resetDeadConnViability() {
	if tr.verifyDeadAfter <= 0 {
		return
	}

	tr.mu.RLock()
	pool, ok := tr.mu.connectionPool.(*multiServerPool)
	tr.mu.RUnlock()
	if !ok {
		return
	}

	_, dead := pool.connectionsByState()
	cutoff := time.Now().Add(-tr.verifyDeadAfter)

	for _, conn := range dead {
		if conn.seed {
			continue
		}
		// Skip connections that aren't currently dead or whose viability mark is
		// already clear -- nothing to expire.
		if conn.deadSinceIsZero() || !conn.loadConnState().lifecycle().has(lcViable) {
			continue
		}
		if conn.loadDeadSince().After(cutoff) {
			continue // not dead long enough yet
		}
		conn.mu.Lock()
		if err := conn.casLifecycle(conn.loadConnState(), 0, 0, lcViable); err == nil {
			Debug().Str("conn", conn.URLString).Time("dead_since", conn.loadDeadSince()).Msg("resetDeadConnViability: cleared lcViable")
		}
		conn.mu.Unlock()
	}
}

// requestCatRefresh signals the discovery loop that shard placement data
// may be stale (e.g., a connection error suggests a node went down).
// Lock-free: sets an atomic flag consumed by discoveryLoop.
func (tr *Transport) requestCatRefresh() {
	tr.catRefreshNeeded.Store(true)
}

// requestDiscoveryNow signals the discovery loop to run a full node +
// catalog discovery on its next wake-up, rather than waiting for the
// regular interval. Used after large topology changes.
// Lock-free: sets an atomic flag consumed by discoveryLoop.
func (tr *Transport) requestDiscoveryNow() {
	tr.discoveryNeeded.Store(true)
}

const (
	// minCatRefreshInterval is the absolute floor for failure-triggered
	// shard catalog refreshes. Even if every connection is flagged, the
	// catalog timer won't fire more frequently than this.
	minCatRefreshInterval = 5 * time.Second
)

// catRefreshTimeout bounds the time spent on a standalone /_cat/shards
// refresh triggered by the follow-up timer. Prevents a stalled HTTP
// request from blocking subsequent refreshes indefinitely.
const catRefreshTimeout = 10 * time.Second

// clearAllNeedsCatUpdate clears the lcNeedsCatUpdate flag on all connections
// in the pool. Called after a successful /_cat/shards refresh confirms current
// shard placement.
func (tr *Transport) clearAllNeedsCatUpdate() {
	tr.mu.RLock()
	pool := tr.mu.connectionPool
	tr.mu.RUnlock()

	if mp, ok := pool.(*multiServerPool); ok {
		mp.mu.RLock()
		for _, conn := range mp.mu.ready {
			conn.clearNeedsCatUpdate() //nolint:errcheck // pool lock held; only errLifecycleNoop possible
		}
		for _, conn := range mp.mu.dead {
			conn.clearNeedsCatUpdate() //nolint:errcheck // pool lock held; only errLifecycleNoop possible
		}
		mp.mu.RUnlock()
	}
}

// fetchAndUpdateShardPlacement fetches shard-to-node mappings from
// /_cat/shards and propagates the data to router policies in the router
// tree. Non-blocking: failures are logged and scored routing falls back
// to minFanOut without shard-aware partitioning.
//
// Gated by discoveryFeatures: when catShardsEnabled() returns false,
// the entire fetch is skipped.
func (tr *Transport) fetchAndUpdateShardPlacement(ctx context.Context) {
	if !tr.discoveryFeatures.catShardsEnabled() {
		return
	}

	shardPlacement, err := tr.getShardPlacement(ctx)
	if err != nil {
		Debug().Err(err).Msg("Discovery: shard placement fetch failed (continuing with minFanOut)")
		return
	}

	// Enrich placement data with routing metadata (routing_num_shards and
	// number_of_shards) for indexes with a cache entry but no routing
	// metadata yet. This is a one-time fetch per index from
	// _cluster/state/metadata. Both values are needed for murmur3
	// shard-exact routing; number_of_shards from metadata is the
	// authoritative shard count (the _cat/shards-derived count can be
	// transiently wrong during shard relocation).
	if tr.discoveryFeatures.routingNumShardsEnabled() {
		tr.fetchRoutingNumShards(ctx, shardPlacement)
	}

	// Count active nodes for fan-out clamping.
	tr.mu.RLock()
	pool := tr.mu.connectionPool
	tr.mu.RUnlock()

	activeNodeCount := 0
	if pool != nil {
		activeNodeCount = len(pool.URLs())
	}

	// Walk the router's policy tree and update any index caches.
	updateShardPlacementTree(tr.router, shardPlacement, activeNodeCount)

	// Shard placement is now fresh -- clear needsCatUpdate on all connections
	// so they can re-enter scored routing candidate sets.
	tr.clearAllNeedsCatUpdate()

	// Clear the atomic flag so the discovery loop doesn't schedule a
	// redundant cat-only refresh on its next wake-up.
	tr.catRefreshNeeded.Store(false)
}

// Shard state constants from OpenSearch's IndexShardState.
// Only STARTED shards are considered healthy for routing.
const (
	// shardStateStarted indicates the shard is fully allocated and serving requests.
	shardStateStarted = "STARTED"

	// shardStateInitializing indicates the shard is being recovered or created.
	// The node is not ready to serve requests for this shard.
	shardStateInitializing = "INITIALIZING"

	// shardStateRelocating indicates the shard is being moved to another node.
	// The source node is draining; the target may not be ready yet.
	shardStateRelocating = "RELOCATING"

	// shardStateUnassigned indicates the shard has no node allocated.
	shardStateUnassigned = "UNASSIGNED"
)

// Shard type constants from the /_cat/shards prirep column.
const (
	shardTypePrimary = "p" // Primary shard copy
	shardTypeReplica = "r" // Replica shard copy
)

// catShardsEntry represents a single row from /_cat/shards?format=json.
type catShardsEntry struct {
	Index  string `json:"index"`  // Index name
	Shard  string `json:"shard"`  // Shard number (string from _cat API)
	PriRep string `json:"prirep"` // shardTypePrimary or shardTypeReplica
	State  string `json:"state"`  // shardState* constants
	Node   string `json:"node"`   // Node name (empty for UNASSIGNED)
}

// shardNodeInfo holds per-node shard placement details for an index.
type shardNodeInfo struct {
	Primaries int // Number of primary shards on this node
	Replicas  int // Number of replica shards on this node
}

// shardNodes tracks which nodes host a specific shard number.
// Used by murmur3 shard-exact routing to find the node(s) holding
// the target shard.
type shardNodes struct {
	Primary  string   // Node name hosting the primary copy ("" if unknown/unassigned)
	Replicas []string // Node names hosting replica copies
}

// indexShardPlacement holds the full shard placement data for a single index.
type indexShardPlacement struct {
	// Nodes maps node name -> shard counts on that node.
	// Keyed by the /_cat/shards "node" column, which returns node names.
	// Used for aggregate scoring (replica-preference cost multiplier).
	Nodes map[string]*shardNodeInfo

	// NumberOfPrimaryShards is the count of distinct primary shard numbers
	// for this index. Derived from /_cat/shards by counting distinct
	// entries where prirep == "p".
	NumberOfPrimaryShards int

	// RoutingNumShards is the index's routing_num_shards metadata value,
	// fetched from _cluster/state/metadata. Zero until populated.
	RoutingNumShards int

	// RoutingPartitionSize is the index's index.routing_partition_size; see
	// indexShardMap.RoutingPartitionSize.
	RoutingPartitionSize int

	// Replication is the index's index.replication.type, fetched with
	// RoutingNumShards.
	Replication ReplicationType

	// ShardToNodes maps shard number -> the nodes hosting that shard.
	// Used by murmur3 shard-exact routing to resolve the target shard
	// to specific node(s) for direct routing.
	ShardToNodes map[int]*shardNodes
}

// nodeNameSet returns the set of node names for use by rendezvousTopK's hard partition.
func (p *indexShardPlacement) nodeNameSet() map[string]struct{} {
	if p == nil || len(p.Nodes) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(p.Nodes))
	for name := range p.Nodes {
		set[name] = struct{}{}
	}
	return set
}

// getShardPlacement fetches /_cat/shards?format=json&h=index,shard,prirep,state,node
// and returns a map from index name to its shard placement data.
//
// Only shards in [shardStateStarted] are included -- INITIALIZING, RELOCATING, and
// UNASSIGNED shards are skipped because their nodes are not ready to serve
// requests for those shards.
//
// Requires the indices:monitor/stats cluster permission. If the client's
// credentials lack this privilege, the call returns an error and callers
// should fall back gracefully.
func (tr *Transport) getShardPlacement(ctx context.Context) (map[string]*indexShardPlacement, error) {
	ctx, cancel := tr.withRequestTimeout(ctx)
	defer cancel()

	shardsPath, err := ospath.CatShardsPath{}.Build()
	if err != nil {
		return nil, fmt.Errorf("building shard placement path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, shardsPath, nil)
	if err != nil {
		return nil, fmt.Errorf("creating shard placement request: %w", err)
	}
	req.URL.RawQuery = "format=json&h=index,shard,prirep,state,node"

	conn, err := getConnectionFromPool(tr, req)
	if err != nil && errors.Is(err, ErrNoConnections) && tr.seedFallbackPool != nil {
		conn, err = tr.seedFallbackPool.Next()
	}
	if err != nil {
		return nil, fmt.Errorf("getting connection for shard placement: %w", err)
	}

	if err = tr.prepareInternalRequest(conn.URL, req, nil); err != nil {
		return nil, err
	}

	res, err := tr.transport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("shard placement request failed: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("nil response from /_cat/shards")
	}
	// Drain on close: this raw RoundTrip path (Stream); body is caller-owned, and
	// json.Decode below stops at the end of the JSON value without consuming any
	// trailing bytes, so a plain Close would defeat keep-alive on both the
	// non-200 return and the healthy path.
	defer func() {
		if res.Body != nil {
			//nolint:errcheck // best-effort drain before close on a cleanup path
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/_cat/shards returned status %d", res.StatusCode)
	}

	if res.Body == nil {
		return nil, fmt.Errorf("nil response body from /_cat/shards")
	}

	var entries []catShardsEntry
	if err := json.NewDecoder(res.Body).Decode(&entries); err != nil {
		return nil, fmt.Errorf("parsing /_cat/shards response: %w", err)
	}

	// Build index -> node placement, filtering to healthy shards only.
	// allPrimaryShards tracks distinct primary shard numbers per index across
	// ALL states (STARTED, RELOCATING, INITIALIZING, etc.) so a shard in flight
	// still contributes to NumberOfPrimaryShards. Counting from ShardToNodes
	// alone would undercount during a relocation window.
	result := make(map[string]*indexShardPlacement)
	allPrimaryShards := make(map[string]map[int]struct{})
	for _, entry := range entries {
		if entry.Index == "" {
			continue
		}

		// Track distinct primary shard numbers regardless of state, so a
		// relocating shard (RELOCATING source row + INITIALIZING destination
		// row, neither STARTED) still appears in the count.
		if entry.PriRep == shardTypePrimary {
			if shardNum, shardErr := strconv.Atoi(entry.Shard); shardErr == nil {
				perIndex, ok := allPrimaryShards[entry.Index]
				if !ok {
					perIndex = make(map[int]struct{})
					allPrimaryShards[entry.Index] = perIndex
				}
				perIndex[shardNum] = struct{}{}
			}
		}

		if entry.Node == "" {
			continue // Unassigned shard (no node)
		}
		if entry.State != shardStateStarted {
			continue // Skip unhealthy states
		}

		placement, ok := result[entry.Index]
		if !ok {
			placement = &indexShardPlacement{
				Nodes:        make(map[string]*shardNodeInfo),
				ShardToNodes: make(map[int]*shardNodes),
			}
			result[entry.Index] = placement
		}

		// Update per-node aggregate counts (existing scoring).
		info, ok := placement.Nodes[entry.Node]
		if !ok {
			info = &shardNodeInfo{}
			placement.Nodes[entry.Node] = info
		}

		// Parse shard number for per-shard tracking.
		shardNum, shardErr := strconv.Atoi(entry.Shard)

		switch entry.PriRep {
		case shardTypePrimary:
			info.Primaries++
			if shardErr == nil {
				copies := placement.ShardToNodes[shardNum]
				if copies == nil {
					copies = &shardNodes{}
					placement.ShardToNodes[shardNum] = copies
				}
				copies.Primary = entry.Node
			}
		case shardTypeReplica:
			info.Replicas++
			if shardErr == nil {
				copies := placement.ShardToNodes[shardNum]
				if copies == nil {
					copies = &shardNodes{}
					placement.ShardToNodes[shardNum] = copies
				}
				copies.Replicas = append(copies.Replicas, entry.Node)
			}
		}
	}

	// Compute NumberOfPrimaryShards per index from the cross-state primary set,
	// not from ShardToNodes alone. ShardToNodes is filtered to STARTED entries
	// (RELOCATING/INITIALIZING rows are excluded), so a relocating shard would
	// be missing there but is still counted in allPrimaryShards.
	for indexName, placement := range result {
		if perIndex, ok := allPrimaryShards[indexName]; ok {
			placement.NumberOfPrimaryShards = len(perIndex)
			continue
		}
		// Fallback: nothing tracked across states (shouldn't happen for a
		// healthy index, but stay defensible). Count from ShardToNodes.
		primaryCount := 0
		for _, copies := range placement.ShardToNodes {
			if copies.Primary != "" {
				primaryCount++
			}
		}
		placement.NumberOfPrimaryShards = primaryCount
	}

	return result, nil
}

// fetchRoutingNumShards fetches routing metadata (routing_num_shards,
// number_of_shards and routing_partition_size) from the cluster state for
// indexes with a cache entry but no routing metadata yet. This is a one-time
// fetch per index --once populated, the values are stored in the
// indexShardMap and persist across subsequent discovery cycles.
//
// Indexes without an entry in any of the router's caches are skipped:
// updateFromDiscovery keeps placement only in existing entries, so their
// metadata would be dropped and fetched again every cycle. With no cache in
// the policy tree nothing is fetched. See indexCache.register for how an
// index gets an entry.
//
// These values are needed for murmur3 shard-exact routing:
//
//	shard = floorMod(hash, routingNumShards) / routingFactor
//
// where routingFactor = routingNumShards / numberOfShards. On an index with
// routing_partition_size above 1 the hash also includes a partition offset
// (see indexShardMap.RoutingPartitionSize).
//
// number_of_shards from index settings is the authoritative shard count.
// The _cat/shards-derived count can be transiently wrong when shards are
// RELOCATING (e.g., during cluster rebalancing triggered by security plugin
// audit index creation), leading to an incorrect routing_factor and wrong
// shard computations.
//
// Server reference:
//
//	OperationRouting.java:calculateScaledShardId
//	MetadataCreateIndexService.java:calculateNumRoutingShards
func (tr *Transport) fetchRoutingNumShards(ctx context.Context, shardPlacement map[string]*indexShardPlacement) {
	if tr.router == nil || len(shardPlacement) == 0 {
		return
	}

	// Find which indexes need routing metadata by checking every cache in
	// the policy tree; updateShardPlacementTree writes to all of them.
	routerPolicy, ok := tr.router.(Policy)
	if !ok {
		return
	}
	caches := findRouterCaches(routerPolicy)
	var needFetch []string
	for indexName := range shardPlacement {
		var cached *indexShardMap
		hasEntry := false
		for _, cache := range caches {
			entry := cache.entryFor(indexName)
			if entry == nil {
				continue
			}
			hasEntry = true
			if sm := entry.shardMap.Load(); sm != nil && sm.RoutingNumShards != 0 {
				cached = sm
				break
			}
		}
		if !hasEntry {
			continue
		}

		if cached == nil {
			needFetch = append(needFetch, indexName)
			continue
		}

		// Already cached -- carry forward into the placement data.
		shardPlacement[indexName].RoutingNumShards = cached.RoutingNumShards
		shardPlacement[indexName].Replication = cached.Replication
		shardPlacement[indexName].RoutingPartitionSize = cached.RoutingPartitionSize
		if cached.NumberOfPrimaryShards > 0 {
			shardPlacement[indexName].NumberOfPrimaryShards = cached.NumberOfPrimaryShards
		}
	}

	if len(needFetch) == 0 {
		return
	}

	rns, err := tr.getRoutingMeta(ctx, needFetch)
	if err != nil {
		Debug().
			Int("index_count", len(needFetch)).
			Err(err).
			Msg("Discovery: routing metadata fetch failed for indexes (shard-exact routing unavailable)")
		return
	}

	for indexName, meta := range rns {
		if placement, ok := shardPlacement[indexName]; ok {
			placement.RoutingNumShards = meta.RoutingNumShards
			placement.Replication = meta.Replication
			placement.RoutingPartitionSize = meta.RoutingPartitionSize
			// Use the authoritative number_of_shards from index metadata
			// rather than the _cat/shards-derived count, which can be
			// transiently wrong when shards are RELOCATING.
			if meta.NumberOfShards > 0 {
				placement.NumberOfPrimaryShards = meta.NumberOfShards
			}
		}
	}
}

// indexRoutingMeta holds the authoritative routing metadata for an index,
// fetched from _cluster/state/metadata. These values are immutable for the
// lifetime of an index and are needed by murmur3 shard-exact routing.
type indexRoutingMeta struct {
	RoutingNumShards     int             // Hash modulus (e.g. 640 for a 5-shard index)
	NumberOfShards       int             // Configured number_of_shards from index settings
	Replication          ReplicationType // index.replication.type
	RoutingPartitionSize int             // index.routing_partition_size; see indexShardMap.RoutingPartitionSize
}

// index.replication.type values, as the server spells them.
const (
	replicationTypeDocument = "DOCUMENT"
	replicationTypeSegment  = "SEGMENT"
)

// parseReplicationType reads an index.replication.type setting as the server
// does (Metadata.isSegmentReplicationEnabled): SEGMENT, in any case, is segment
// replication, and any other value, an absent setting among them, is document
// replication.
func parseReplicationType(s string) ReplicationType {
	if strings.EqualFold(s, replicationTypeSegment) {
		return ReplicationSegment
	}

	return ReplicationDocument
}

const (
	// routingMetadataPath is the cluster-state endpoint routing metadata is read from.
	routingMetadataPath = "/_cluster/state/metadata"

	// routingMetadataFilter limits the cluster-state response to the routing fields.
	routingMetadataFilter = "filter_path=metadata.indices.*.routing_num_shards," +
		"metadata.indices.*.settings.index.number_of_shards," +
		"metadata.indices.*.settings.index.routing_partition_size," +
		"metadata.indices.*.settings.index.replication.type"

	// routingMetadataMaxLineLength matches OpenSearch's default http.max_initial_line_length.
	routingMetadataMaxLineLength = 4096
)

// calcHTTPLineLen returns the length of req's HTTP/1.1 request line, the value
// OpenSearch checks against http.max_initial_line_length.
func calcHTTPLineLen(req *http.Request) int {
	return len(req.Method + " " + req.URL.RequestURI() + " HTTP/1.1")
}

// getRoutingMeta fetches routing metadata (routing_num_shards, number_of_shards
// and routing_partition_size) for the given indexes from _cluster/state/metadata.
//
// number_of_shards from index settings is the authoritative shard count,
// unlike the _cat/shards-derived count which can be transiently wrong when
// shards are RELOCATING or INITIALIZING. The server's shard routing formula
// uses the configured number_of_shards (via routingFactor), so the client
// must use the same value for correct murmur3 shard computation.
func (tr *Transport) getRoutingMeta(ctx context.Context, indexes []string) (map[string]indexRoutingMeta, error) {
	result := make(map[string]indexRoutingMeta, len(indexes))
	if len(indexes) == 0 {
		return result, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, routingMetadataPath+"/", nil)
	if err != nil {
		return nil, fmt.Errorf("creating routing metadata request: %w", err)
	}
	req.URL.RawQuery = routingMetadataFilter

	conn, err := getConnectionFromPool(tr, req)
	if err != nil && errors.Is(err, ErrNoConnections) && tr.seedFallbackPool != nil {
		conn, err = tr.seedFallbackPool.Next()
	}
	if err != nil {
		return nil, fmt.Errorf("getting connection for routing metadata: %w", err)
	}

	tr.setReqURL(conn.URL, req)
	requestOverhead := calcHTTPLineLen(req)

	for len(indexes) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		requestLength, batchSize := requestOverhead, 0
		for batchSize < len(indexes) {
			// ospath.ClusterStatePath escapes each index name with url.PathEscape.
			indexLength := len(url.PathEscape(indexes[batchSize]))
			if batchSize > 0 {
				indexLength++ // Comma between index names.
			}
			if requestLength+indexLength > routingMetadataMaxLineLength {
				break
			}

			requestLength += indexLength
			batchSize++
		}

		if batchSize == 0 {
			return nil, fmt.Errorf(
				"routing metadata request for index %q exceeds the %d-byte request-line limit",
				indexes[0], routingMetadataMaxLineLength,
			)
		}

		batchPath, err := ospath.ClusterStatePath{Metric: []string{"metadata"}, Indices: indexes[:batchSize]}.Build()
		if err != nil {
			return nil, fmt.Errorf("building routing metadata path: %w", err)
		}
		decodedPath, err := url.PathUnescape(batchPath)
		if err != nil {
			return nil, fmt.Errorf("decoding routing metadata path: %w", err)
		}

		// RequestTimeout bounds each batch, like a transport attempt, rather
		// than the whole call; ctx still bounds the loop.
		batchCtx, cancelBatch := tr.withRequestTimeout(ctx)
		batchReq := req.Clone(batchCtx)
		// prepareInternalRequest adds the node's base path to each logical path.
		batchReq.URL.RawPath = batchPath
		batchReq.URL.Path = decodedPath

		metadata, err := tr.getRoutingMetaBatch(batchReq, conn)
		cancelBatch()
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		maps.Copy(result, metadata)
		indexes = indexes[batchSize:]
	}

	return result, nil
}

// getRoutingMetaBatch sends one sized request and closes its response before
// the next batch starts.
func (tr *Transport) getRoutingMetaBatch(req *http.Request, conn *Connection) (map[string]indexRoutingMeta, error) {
	if err := tr.prepareInternalRequest(conn.URL, req, nil); err != nil {
		return nil, err
	}
	if calcHTTPLineLen(req) > routingMetadataMaxLineLength {
		return nil, fmt.Errorf("prepared routing metadata request exceeds the %d-byte request-line limit", routingMetadataMaxLineLength)
	}

	res, err := tr.transport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("routing metadata request failed: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("nil response from _cluster/state/metadata")
	}
	// Drain on close: raw RoundTrip path, and the json.Decode below leaves any
	// trailing bytes unread, so a plain Close would defeat keep-alive on both
	// the non-200 return and the healthy path.
	defer func() {
		if res.Body != nil {
			//nolint:errcheck // best-effort drain before close on a cleanup path
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("_cluster/state/metadata returned status %d", res.StatusCode)
	}

	if res.Body == nil {
		return nil, fmt.Errorf("nil response body from _cluster/state/metadata")
	}

	// Response shape:
	// {"metadata":{"indices":{"idx":{
	//   "routing_num_shards": 640,
	//   "settings": {"index": {"number_of_shards": "5", "routing_partition_size": "2", "replication": {"type": "SEGMENT"}}}
	// }}}}
	var clusterState struct {
		Metadata struct {
			Indices map[string]struct {
				RoutingNumShards int `json:"routing_num_shards"`
				Settings         struct {
					Index struct {
						NumberOfShards       string `json:"number_of_shards"`
						RoutingPartitionSize string `json:"routing_partition_size"`
						Replication          struct {
							Type string `json:"type"`
						} `json:"replication"`
					} `json:"index"`
				} `json:"settings"`
			} `json:"indices"`
		} `json:"metadata"`
	}
	if err := json.NewDecoder(res.Body).Decode(&clusterState); err != nil {
		return nil, fmt.Errorf("parsing _cluster/state/metadata response: %w", err)
	}

	result := make(map[string]indexRoutingMeta, len(clusterState.Metadata.Indices))
	for name, meta := range clusterState.Metadata.Indices {
		if meta.RoutingNumShards > 0 {
			rm := indexRoutingMeta{
				RoutingNumShards: meta.RoutingNumShards,
				Replication:      parseReplicationType(meta.Settings.Index.Replication.Type),
			}
			if n, err := strconv.Atoi(meta.Settings.Index.NumberOfShards); err == nil && n > 0 {
				rm.NumberOfShards = n
			}
			if n, err := strconv.Atoi(meta.Settings.Index.RoutingPartitionSize); err == nil && n > 0 {
				rm.RoutingPartitionSize = n
			}
			result[name] = rm
		}
	}

	return result, nil
}
