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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/dnscache"
	"golang.org/x/sync/errgroup"

	"github.com/opensearch-project/opensearch-go/v5/debuglog"
	bufbody "github.com/opensearch-project/opensearch-go/v5/internal/body"
	"github.com/opensearch-project/opensearch-go/v5/internal/envvars"
	json "github.com/opensearch-project/opensearch-go/v5/internal/jsonx"
	"github.com/opensearch-project/opensearch-go/v5/internal/version"
	"github.com/opensearch-project/opensearch-go/v5/signer"
)

const (
	// Version is the package version as a string.
	Version                      = version.Client
	defaultMaxRetries            = 6
	defaultHealthCheckMaxRetries = 6

	// defaultRetryBackoffBase is the default backoff's ceiling before the first
	// retry; the ceiling doubles for each retry after it, and the delay is drawn
	// uniformly from zero to the ceiling (full jitter). defaultRetryBudget bounds
	// the delays of one request's retries together.
	defaultRetryBackoffBase      = 100 * time.Millisecond
	defaultRetryBudget           = 5 * time.Second
	defaultHealthCheckTimeout    = 5 * time.Second
	defaultRetryJitter           = 0.1
	defaultMaxRetryClusterHealth = 4 * time.Hour

	// defaultDiscoverNodesInterval keeps the discovery loop running by default.
	// The loop is also the only thing that refreshes /_cat/shards, so without
	// it a node flagged by a failed request stays out of shard-aware routing.
	// 30s matches the node stats polling ceiling (defaultNodeStatsIntervalMax).
	defaultDiscoverNodesInterval = 30 * time.Second
)

var (
	reGoVersion          = regexp.MustCompile(`go(\d+\.\d+\..+)`)
	errHealthCheckFailed = errors.New("connection health check error")

	// ErrResponseBodyRead identifies an error that occurred while reading the
	// response body. Callers that receive a non-nil response together with a
	// non-nil error can use [errors.Is] against this sentinel to distinguish a
	// genuine body-read failure from an unrelated transport error returned
	// alongside a response (for example, context cancellation during retry
	// backoff after a retryable status was received).
	ErrResponseBodyRead = errors.New("error reading response body")
)

// getConnectionFromPool gets a connection and handles client locking internally.
func getConnectionFromPool(c *Transport, req *http.Request) (*Connection, error) {
	if c.router != nil {
		// Use request routing
		hop, err := c.router.Route(req.Context(), req)
		return hop.Conn, err
	}

	// Fall back to original connection pool behavior
	c.mu.RLock()
	connectionPool := c.mu.connectionPool
	c.mu.RUnlock()
	conn, err := connectionPool.Next()
	return conn, err
}

// Interface is the HTTP client contract used by the OpenSearch API layer.
//
// Implementations may return a non-nil *http.Response together with a non-nil
// error (for example, when the response was received but body reading failed,
// or when context cancellation races a retry). Callers must treat a nil
// response, not a non-nil error, as the signal for a hard transport failure.
// The caller owns the response body and must close it.
type Interface interface {
	Stream(*http.Request) (*http.Response, error)
	Request(*http.Request) (*http.Response, error)
}

// OpenSearchInfo represents the root endpoint response structure for health checks.
// Non-pointer fields are guaranteed present in all supported OpenSearch versions (>=1.3.0).
// Pointer fields may be missing in certain configurations or versions.
type OpenSearchInfo struct {
	// Permanent fields - guaranteed since OpenSearch 1.3.0
	Name        string `json:"name"`         // Node name
	ClusterName string `json:"cluster_name"` // Cluster name
	ClusterUUID string `json:"cluster_uuid"` // Cluster UUID
	Tagline     string `json:"tagline"`      // "The OpenSearch Project: https://opensearch.org/"
	Version     struct {
		// Permanent fields - guaranteed since OpenSearch 1.3.0
		Number                           string `json:"number"`                              // Version number, e.g. "1.3.0"
		BuildType                        string `json:"build_type"`                          // Build type: "tar", "docker", etc.
		BuildHash                        string `json:"build_hash"`                          // Git commit hash
		BuildDate                        string `json:"build_date"`                          // Build timestamp
		BuildSnapshot                    bool   `json:"build_snapshot"`                      // Is snapshot build
		LuceneVersion                    string `json:"lucene_version"`                      // Underlying Lucene version
		MinimumWireCompatibilityVersion  string `json:"minimum_wire_compatibility_version"`  // Minimum wire protocol version
		MinimumIndexCompatibilityVersion string `json:"minimum_index_compatibility_version"` // Minimum index compatibility version

		// Conditional fields - may be missing in specific configurations
		Distribution *string `json:"distribution,omitempty"` // "opensearch" - missing when compatibility mode enabled in 1.3.x
	} `json:"version"`
}

// lookupEnvFunc is the signature of os.LookupEnv.
type lookupEnvFunc = func(name string) (string, bool)

// Config represents the configuration of HTTP client.
type Config struct {
	URLs     []*url.URL
	Username string
	// Password for HTTP Basic Authentication.
	Password string // #nosec G117
	// APIKey authenticates via the Authorization: ApiKey <key> header, where the
	// value is the token returned by the Create API Key API (prefixed "os_").
	// URL userinfo and an existing Authorization header take precedence; APIKey
	// takes precedence over Username/Password.
	APIKey string // #nosec G117

	Header http.Header
	CACert []byte

	// InsecureSkipVerify disables TLS certificate verification.
	// When true, the transport's TLS config is set to skip verification,
	// cloning the existing transport (or http.DefaultTransport) to preserve
	// connection pooling, HTTP/2, and other defaults.
	// This avoids the need to construct a custom http.Transport just for TLS,
	// which is error-prone (bare transports lose DefaultTransport defaults).
	InsecureSkipVerify bool

	Signer signer.Signer

	RetryOnStatus []int
	DisableRetry  bool
	// EnableRetryOnTimeout retries an attempt that failed with a timeout
	// (net.Error.Timeout). Timeouts are not retried by default.
	EnableRetryOnTimeout bool
	MaxRetries           int
	// RetryBackoff returns the delay before retry attempt, counted from 1. When nil,
	// the delay is drawn uniformly from zero to 100ms doubled for each retry after
	// the first (exponential backoff with full jitter), so that clients refused
	// together do not retry together.
	RetryBackoff func(attempt int) time.Duration
	// RetryBudget bounds the delays of one request's retries together: a retry
	// whose delay would take the total past it is not made, and the last response
	// or error is returned. Zero selects 5s; a negative value sets no bound.
	RetryBudget time.Duration

	// RequestTimeout sets an per-attempt timeout for each HTTP round-trip.
	// When set, a context deadline is applied to each individual request attempt
	// (including each retry). This bounds the maximum time a single RoundTrip
	// can block, preventing indefinite hangs on stalled connections.
	// A timeout also marks the node, so the next request to it carries
	// Request.Close and net/http retires the pooled connection: no new requests
	// are put on it, the streams already there finish, and it is closed when the
	// last one does. Otherwise an HTTP/2 retry would be multiplexed onto the
	// same stalled connection and never dial. A caller's own expiring context
	// deadline does not mark anything: that reports the caller gave up, not that
	// the connection is bad. See [Connection.drainingConn].
	// The same timeout bounds node discovery, shard placement, and routing
	// metadata requests, including reading and draining their response bodies.
	// Earlier caller and catalog-refresh deadlines still take precedence.
	// 0 = no per-attempt timeout (default), >0 = explicit timeout.
	RequestTimeout time.Duration

	// DNSCacheRefresh controls how often the client-side DNS cache re-resolves
	// cached hostnames. When the resolver is briefly unreachable, the
	// last-known-good address continues to be served until the resolver recovers.
	// The cache is only installed when no custom Transport is provided. Because
	// Go's resolver does not expose record TTLs, the interval is a re-resolution
	// cadence rather than a per-record TTL.
	// 0 = default (60s), <0 = disable caching, >0 = explicit interval.
	DNSCacheRefresh time.Duration

	// DNSDialTimeout sets the dial timeout of the net.Dialer behind the
	// client-side DNS cache (see DNSCacheRefresh); only applies when the cache is
	// installed (no custom Transport).
	// 0 = default (30s), <0 = no dial timeout, >0 = explicit timeout.
	DNSDialTimeout time.Duration

	// DNSKeepAlive sets the keep-alive interval of the net.Dialer behind the
	// client-side DNS cache (see DNSCacheRefresh); only applies when the cache is
	// installed (no custom Transport).
	// 0 = default (30s), <0 = disable keep-alive probes, >0 = explicit interval.
	DNSKeepAlive time.Duration

	// DNSTimeout bounds each cache refresh lookup behind the client-side DNS
	// cache (see DNSCacheRefresh); only applies when the cache is installed (no
	// custom Transport). Refresh lookups run sequentially, so this prevents one
	// hung resolution from stalling a refresh tick.
	// 0 = default (10s), <0 = no per-lookup timeout, >0 = explicit timeout.
	DNSTimeout time.Duration

	// Compressor encodes request bodies and sets the matching Content-Encoding
	// header; see [GZip] and [None], or implement [Compressor] to use another
	// codec. [GZip] with gzip.DefaultCompression, which the standard library
	// runs as level 6, is the usual choice and is what CompressRequestBody
	// uses. nil leaves the choice to CompressRequestBody. New returns an error
	// for a Compressor that is not usable; see [Compressor], and when
	// CompressorTable is also set. To choose the Compressor by server version,
	// set CompressorTable instead.
	//
	// A compressor is skipped for a request whose caller already set any
	// non-empty Content-Encoding value: the caller chose the body's encoding,
	// and compressing would replace their header with the compressor's own
	// encoding, mislabeling a body that was already encoded. A Content-Encoding
	// in Header applies to every request and says nothing about a given body, so
	// it does not count.
	Compressor Compressor

	// CompressorTable chooses the Compressor by the OpenSearch version of the
	// cluster, for an encoding only some versions decode, such as zstd.
	// It cannot be set together with Compressor: New returns an error for that,
	// and for a table that is not usable. CompressMinBytes applies to every
	// Compressor the table resolves to, and the skip rules for Compressor
	// apply. It takes precedence over the deprecated CompressRequestBody. See
	// [CompressorTable] for how versions are read.
	CompressorTable *CompressorTable

	// CompressRequestBody gzip-compresses request bodies at
	// gzip.DefaultCompression when Compressor and CompressorTable are nil. A
	// non-nil Compressor, including [None], or a CompressorTable takes
	// precedence.
	//
	// Deprecated: Use Compressor. [GZip] with gzip.DefaultCompression gives the
	// same output.
	CompressRequestBody bool

	// CompressMinBytes is the shortest request body, in bytes, that is
	// compressed; a shorter one is sent as it is. 0 selects 4096; the
	// measurements behind it are in compress/README.md, "Minimum body size". A
	// negative value compresses every body. A body whose length is not known is
	// always compressed.
	CompressMinBytes int

	EnableDebugLogger bool

	// DebugLogger receives the client's internal debug records. Supplying one
	// enables debug logging and takes precedence over EnableDebugLogger, which
	// selects the built-in stderr logger instead.
	//
	// The installed logger is process-global: the last client constructed wins,
	// and Debug returns an event backed by it for every client in the process.
	DebugLogger debuglog.Logger

	// DiscoverNodesInterval sets how often the client rediscovers nodes and
	// refreshes shard placement (/_nodes and /_cat/shards).
	// 0 = use default (30s when a Router is in use, disabled otherwise),
	// >0 = explicit interval, <0 = disabled.
	// Default: 30s with a Router
	DiscoverNodesInterval time.Duration

	// DiscoveryHealthCheckRetries sets the number of health check retries during node discovery.
	// During cold start, health checks are performed asynchronously without blocking.
	// During running cluster discovery, health checks are performed with retries before adding nodes.
	// Default: 3
	DiscoveryHealthCheckRetries int

	// HealthCheckTimeout sets the timeout for individual health check requests.
	// 0 = use default (5s), >0 = explicit timeout, <0 = disable timeout
	// Default: 5s
	HealthCheckTimeout time.Duration

	// HealthCheckMaxRetries sets the maximum number of health check retries.
	// 0 = use default (6), >0 = explicit count, <0 = disable retries
	// Default: 6
	HealthCheckMaxRetries int

	// HealthCheckJitter sets the jitter factor for health check retry backoff.
	// 0.0 = use default (0.1), >0.0 = explicit jitter factor, <0.0 = disable jitter
	// Default: 0.1 (10% jitter)
	HealthCheckJitter float64

	// ResurrectTimeoutInitial sets the initial timeout for health check retries on dead connections.
	// Uses exponential backoff: initial * 2^(failures-1), capped at ResurrectTimeoutMax.
	// 0 = use default (5s), >0 = explicit timeout
	// Default: 5s
	ResurrectTimeoutInitial time.Duration

	// ResurrectTimeoutMax caps the base timeout before jitter is applied.
	// The actual wait will be baseTimeout (capped here) + random jitter.
	// 0 = use default (30s), >0 = explicit max
	// Default: 30s
	ResurrectTimeoutMax time.Duration

	// ResurrectTimeoutFactorCutoff sets the exponential backoff cutoff factor for dead connection resurrection.
	// 0 = use default (5), >0 = explicit cutoff factor
	// Default: 5
	ResurrectTimeoutFactorCutoff int

	// MinimumResurrectTimeout sets the minimum time before a dead connection can be resurrected.
	// 0 = use default (500ms), >0 = explicit timeout
	// Default: 500ms
	MinimumResurrectTimeout time.Duration

	// JitterScale controls the jitter multiplier for resurrection timeout calculations.
	// Higher values spread out resurrection attempts more, reducing thundering herd effects.
	// 0.0 = use default (0.5), >0.0 = explicit scale factor
	// Default: 0.5
	JitterScale float64

	// MaxRetryClusterHealth controls how often to retry the cluster health probe
	// (/_cluster/health?local=true) on nodes where it was previously unavailable due to
	// missing cluster:monitor/health permission (401 Unauthorized or 403 Forbidden).
	// Jitter from HealthCheckJitter is applied to the interval to prevent thundering herd
	// when multiple connections were probed at similar times.
	// 0 = disable retries entirely (once unavailable, never retry).
	// <0 = disable cluster health probing entirely.
	// >0 = explicit retry interval.
	// Default: 4h
	MaxRetryClusterHealth time.Duration

	// HealthCheckRequestModifier is called on every health check HTTP request before it is sent.
	// This allows injecting custom authentication headers or other modifications without
	// replacing the entire health check function. Applied inside DefaultHealthCheck.
	// Default: nil (no modification)
	HealthCheckRequestModifier func(*http.Request)

	// Connection pool configuration
	MinHealthyConnections int  // Default: 1, proactively open connections on startup only
	SkipConnectionShuffle bool // Default: false, set true to disable connection randomization

	// ActiveListCap sets the maximum number of connections in the ready list's active partition per pool.
	// When discovery adds connections that would exceed this cap, overflow connections
	// are moved to a standby list for later rotation. This caps the number of active
	// connections per client, preventing fan-out overload in large clusters.
	//
	// 0 = auto-derive from server capacity model:
	//   cap = floor(serverMaxNewConnsPerSec * ResurrectTimeoutInitial / clientsPerServer)
	//   With defaults (8 cores): floor(32 * 5 / 8) = 20
	// >0 = explicit cap.
	// <0 = disabled (all connections go to active, standby disabled).
	//
	// Can be overridden by the OPENSEARCH_GO_ACTIVE_LIST_CAP environment variable.
	// Default: 0 (auto-derive)
	ActiveListCap int

	// StandbyRotationInterval sets how often a standby connection is rotated
	// into the ready list (and an active connection is evicted to standby).
	// Requires ActiveListCap > 0 to have any effect.
	// 0 = use DiscoverNodesInterval, >0 = explicit interval, <0 = disabled.
	//
	// Can be overridden by the OPENSEARCH_GO_STANDBY_ROTATION_INTERVAL environment variable.
	// The env var accepts time.ParseDuration format (e.g., "30s", "1m") or an integer
	// number of seconds.
	// Default: 0 (use DiscoverNodesInterval)
	StandbyRotationInterval time.Duration

	// StandbyRotationCount sets how many standby connections are rotated per
	// discovery cycle. Each rotation health-checks one standby and, if healthy,
	// swaps it with a random active connection.
	// 0 = use default (1), >0 = explicit count.
	//
	// Can be overridden by the OPENSEARCH_GO_STANDBY_ROTATION_COUNT environment variable.
	// Default: 1
	StandbyRotationCount int

	// StandbyPromotionChecks sets the number of consecutive successful health
	// checks required before a standby connection can be promoted to active.
	// This pre-warms the connection before it handles production traffic.
	// 0 = use default (3), >0 = explicit count.
	//
	// Can be overridden by the OPENSEARCH_GO_STANDBY_PROMOTION_CHECKS environment variable.
	// Default: 3
	StandbyPromotionChecks int

	// VerifyDeadAfter is the duration a dead connection can be blindly
	// resurrected for use as a zombie connection when no other healthy
	// connections are available. A connection proven reachable (viable) is a
	// zombie candidate until it has been continuously dead for longer than this
	// window, at which point the discovery loop clears the mark so the node must
	// health-check clean again before it can be routed to (or served as a
	// last-resort zombie). Seed connections are always available and never
	// expire this way. 0 = use the default window, <0 = disabled (a viable
	// connection stays a zombie candidate indefinitely), >0 = explicit window.
	//
	// Can be overridden by the OPENSEARCH_GO_VERIFY_DEAD_AFTER environment
	// variable: a boolean true selects the default, false disables it, and any
	// other value is a time.ParseDuration string (e.g. "10m").
	VerifyDeadAfter time.Duration

	// NodeStatsInterval sets the polling interval for /_nodes/_local/stats/jvm,breaker.
	// A background goroutine polls each ready node's JVM heap usage and circuit breaker
	// metrics to detect overloaded nodes and shed load away from them.
	// 0 = auto-derive from cluster size: clamp(liveNodes * clientsPerServer / healthCheckRate, 5s, 30s),
	//     recalculated on each discovery cycle.
	// >0 = explicit fixed interval, <0 = disabled.
	//
	// Can be overridden by the OPENSEARCH_GO_NODE_STATS_INTERVAL environment variable.
	// The env var accepts time.ParseDuration format (e.g., "30s", "1m") or an integer
	// number of seconds. 0 or unset = use programmatic value or default, <0 = disabled.
	// Default: 0 (auto-derive: 5s for small clusters, up to 30s for large clusters)
	NodeStatsInterval time.Duration

	// OverloadedHeapThreshold sets the JVM heap_used_percent threshold for marking a node
	// as overloaded. When a node's heap usage meets or exceeds this value, the node is
	// demoted from the ready list to the dead list until metrics improve.
	// 0 = use default (85), >0 = explicit threshold (percent, 0-100)
	//
	// Can be overridden by the OPENSEARCH_GO_OVERLOADED_HEAP_THRESHOLD environment variable.
	// Default: 85
	OverloadedHeapThreshold int

	// OverloadedBreakerRatio sets the circuit breaker size ratio threshold for marking a node
	// as overloaded. When any breaker's estimated_size / limit_size meets or exceeds this value,
	// the node is considered overloaded.
	// 0.0 = use default (0.90), >0.0 = explicit ratio (0.0-1.0)
	//
	// Can be overridden by the OPENSEARCH_GO_OVERLOADED_BREAKER_RATIO environment variable.
	// Default: 0.90
	OverloadedBreakerRatio float64

	// Health check function for connection pool health validation.
	// When nil (default), uses the built-in health check that validates OpenSearch
	// nodes with GET / requests. Use NoOpHealthCheck to disable health checking.
	// Returns the HTTP response on success, or an error on failure.
	// A nil response with nil error indicates success (used by NoOpHealthCheck).
	// Callers can extract version info, status codes, or other data from the response.
	HealthCheck HealthCheckFunc

	// Transport is the underlying HTTP transport. If nil, a clone of
	// http.DefaultTransport is used, with MaxIdleConns set to DefaultMaxIdleConns
	// and MaxIdleConnsPerHost to DefaultMaxIdleConnsPerHost, and with a
	// process-local DNS cache installed on
	// it (see DNSCacheRefresh). A non-nil Transport keeps its own configuration:
	// CACert and InsecureSkipVerify are applied to a clone of it, and that clone
	// also has HTTP/2 re-enabled when attaching them would otherwise leave it
	// negotiating an HTTP/2 it cannot speak. Set Protocols or TLSNextProto to
	// decide the protocol yourself.
	Transport http.RoundTripper
	Logger    Logger
	Selector  Selector
	Router    Router             // Optional router for cluster-aware request routing
	Observer  ConnectionObserver // Optional observer for connection lifecycle events

	// OperationClassifier maps each request's method and path to the
	// [RequestEvent.RouteName] label reported to observers. When nil, a
	// process-wide classifier built from the standard OpenSearch REST layout is
	// used. Override it only when you route non-standard paths (e.g. a custom
	// Router with its own patterns) and need RouteName to reflect them; the
	// classifier is used for the observability label only and never affects
	// routing. A supplied classifier must be safe for concurrent use.
	OperationClassifier *OperationClassifier

	// ShardCostConfig configures shard cost multipliers for the router's
	// connection scoring. Consumed only when a router is being constructed:
	//
	//   - When Config.Router is set, this field is ignored (the user's router
	//     was already constructed with its own configuration).
	//   - When Config.Router is nil and OPENSEARCH_GO_ROUTER is not explicitly
	//     false (so a router is auto-constructed), this field is applied via
	//     [WithShardCosts].
	//   - Otherwise (no router), this field has no effect.
	//
	// When a router is constructed, OPENSEARCH_GO_SHARD_COST takes precedence
	// over this field for the same-named parameters.
	//
	// Format: bare numeric (sets r:base, the primary read cost at idle) or
	// comma-separated key=value items. Dynamic keys are prefixed with "r:"
	// (r:base, r:amplify, r:exponent) and control the read-primary cost curve.
	// Static keys (unknown, relocating, initializing, replica, write_primary,
	// write_replica) override shard state costs in the lookup tables.
	ShardCostConfig string

	// Context for background operations (node discovery, health checks, stats polling).
	// If nil, context.Background() is used. The transport derives a child context from
	// this, so canceling the parent automatically stops all background goroutines.
	//nolint:containedctx // Config struct is short-lived, context extracted during New()
	Context context.Context

	// ConnectionPoolFunc, if set, builds the connection pool from the seed
	// connections. It receives its own copy of the slice and may keep or
	// modify it.
	ConnectionPoolFunc func([]*Connection, Selector) ConnectionPool

	// AddressResolver is called during node discovery for each node discovered
	// via /_nodes/http. If non-nil, the resolver can rewrite a node's URL before
	// it enters the connection pool. See AddressResolverFunc for return semantics.
	// Default: nil (no address rewriting, exact current behavior).
	AddressResolver AddressResolverFunc

	// MaxAddressResolvers sets the maximum number of concurrent AddressResolverFunc
	// invocations during a single discovery cycle. Each discovered node's resolver
	// call may perform network I/O (e.g. probing a sidecar port), so parallelism
	// reduces total discovery latency.
	// 0 = auto-derive: min(len(nodes), runtime.GOMAXPROCS(0)) per cycle.
	// 1 = serial (no goroutines spawned).
	// >1 = explicit concurrency cap.
	// <0 = unlimited (all nodes resolved concurrently).
	// Default: 0 (auto-derive). Only meaningful when AddressResolver is non-nil.
	MaxAddressResolvers int

	// AddressResolverRunner replaces the built-in resolution handler when set.
	// It receives all discovered nodes and the per-node AddressResolverFunc,
	// and returns resolved addresses. This allows custom orchestration policies:
	// stricter failure handling, retry logic, batched resolution, etc.
	//
	// When set, MaxAddressResolvers is ignored (the runner controls its own
	// concurrency). AddressResolver is still passed to the runner as the
	// per-node resolve function (instrumented with call/error metrics).
	//
	// When nil (default), the built-in handler is used if AddressResolver is set.
	AddressResolverRunner AddressResolverRunnerFunc

	// lookupEnv reads the OPENSEARCH_GO_* overrides; nil reads the process
	// environment. Only in-package tests set it.
	lookupEnv lookupEnvFunc
}

// Transport manages HTTP round-trip concerns: connection pooling, retries,
// node selection, and discovery.
type Transport struct {
	urls      []*url.URL
	username  string
	password  string
	apiKey    string
	header    http.Header
	userAgent string

	signer signer.Signer

	retryOnStatus         []int
	disableRetry          bool
	enableRetryOnTimeout  bool
	maxRetries            int
	retryBackoff          func(attempt int) time.Duration
	retryBudget           time.Duration // 0: unbounded
	requestTimeout        time.Duration
	discoverNodesInterval time.Duration
	verifyDeadAfter       time.Duration

	discoveryHealthCheckRetries int
	healthCheckTimeout          time.Duration
	healthCheckMaxRetries       int
	healthCheckJitter           float64

	resurrectTimeoutInitial      time.Duration
	resurrectTimeoutMax          time.Duration
	resurrectTimeoutFactorCutoff int
	minimumResurrectTimeout      time.Duration
	rttRingSize                  int
	jitterScale                  float64
	serverMaxNewConnsPerSec      float64
	clientsPerServer             float64
	healthCheckRate              float64 // unified: cores * healthCheckRateMultiplier
	maxRetryClusterHealth        time.Duration
	healthCheckRequestModifier   func(*http.Request)

	// Connection pool configuration
	minHealthyConnections int
	skipConnectionShuffle bool

	// Standby pool configuration
	activeListCap           int  // effective value used at runtime (auto-derived or explicit)
	activeListCapConfig     *int // nil = auto-scale with cluster size; non-nil = user-specified value
	standbyRotationInterval time.Duration
	standbyRotationCount    int
	standbyPromotionChecks  int64

	// Node stats and load shedding
	nodeStatsInterval       time.Duration
	nodeStatsIntervalAuto   bool // true when auto-derived from cluster size (recalculated on each tick)
	overloadedHeapThreshold int
	overloadedBreakerRatio  float64

	// Pool congestion quorum: true once at least one connection has reported
	// thread pool configurations. Before quorum, loadCwnd returns a synthetic
	// ceiling based on allocatedProcessors.
	poolInfoReady atomic.Bool
	poolInfoCount atomic.Int32 // connections with known thread pool configs

	// Cluster-wide search pool AIMD for adaptive max_concurrent_shard_requests.
	// The cwnd is updated by pollNodeStats after each full poll cycle and read
	// atomically by poolRouter.Eval.
	clusterSearch clusterSearchAIMD

	// Cluster mean write-coordination rate, updated by pollNodeStats after
	// each full poll cycle and read by the no-index branch of the routers.
	clusterCoord clusterCoordLoad

	healthCheck HealthCheckFunc

	// compressor is never nil: New builds it, resolving a nil Config.Compressor
	// to [None]; see requestCompressor.encoding. It is [None] when table is set.
	compressor *requestCompressor

	// table is the Config.CompressorTable, or nil when it is not set.
	table *compressorTable

	// compressMinBytes is the shortest body of known length that is compressed,
	// by compressor or table; see [Config.CompressMinBytes].
	compressMinBytes int64

	// readBufs holds the buffers readResponseBody reads a body of unknown length
	// into; see readResponseBody. nil, in a Transport not built by New, keeps none.
	readBufs chan *bytes.Buffer

	metrics *metrics

	transport  http.RoundTripper
	logger     Logger
	selector   Selector
	router     Router               // Optional router for cluster-aware routing
	classifier *OperationClassifier // Maps requests to RouteName; defaults to the shared global
	observer   atomic.Pointer[ConnectionObserver]
	poolFunc   func([]*Connection, Selector) ConnectionPool

	// Address resolver
	addressResolver       AddressResolverFunc
	maxAddressResolvers   int
	addressResolverRunner AddressResolverRunnerFunc

	// Seed URL fallback: last-resort pool built from the original seed URLs.
	// Used when all router policies and connection pools are exhausted.
	// Disabled when OPENSEARCH_GO_FALLBACK=false.
	seedFallbackPool     *multiServerPool
	seedFallbackDisabled bool // true when OPENSEARCH_GO_FALLBACK=false

	// Context for background operations like node discovery.
	// This context is created during client initialization and manages the lifecycle
	// of background goroutines (e.g., periodic node discovery).
	//nolint:containedctx // Long-lived context required for background worker lifecycle
	ctx        context.Context
	cancelFunc context.CancelFunc

	// catRefreshNeeded is set by the request path when a connection
	// error suggests shard placement data may be stale. The discovery
	// loop picks up the flag on its next wake.
	catRefreshNeeded atomic.Bool

	// discoveryFeatures controls which server calls are made during
	// the discovery cycle. Parsed from OPENSEARCH_GO_DISCOVERY_CONFIG
	// at client init time and immutable after.
	discoveryFeatures discoveryFeatures

	// discoveryNeeded is set when a large topology change requires
	// an immediate full node + catalog discovery (e.g., after a
	// cluster membership change detected by the request path).
	discoveryNeeded atomic.Bool

	mu struct {
		sync.RWMutex
		connectionPool ConnectionPool // Used for both single-node and multi-node
	}

	// discoverMu serializes discovery and lets callers block until an
	// in-flight discovery completes.  Separate from mu so that
	// discovery waiters never contend with normal request-path readers.
	discoverMu struct {
		sync.Mutex
		cond       *sync.Cond // signaled when inProgress transitions to false
		lastErr    error      // result of the most recent completed discovery
		inProgress bool       // true while a discovery cycle is running
	}
}

// shouldForceH2 reports whether HTTP/2 should be re-enabled on a transport this
// package cloned, because the clone negotiates HTTP/2 over ALPN without being
// able to speak it.
//
// Clone copies TLSClientConfig, which net/http may have populated with an "h2"
// ALPN entry while auto-configuring HTTP/2 on the original, but it drops the
// HTTP/2 wiring so the clone can re-derive it. The clone does not re-derive it,
// because net/http skips HTTP/2 auto-configuration once TLSClientConfig is
// non-nil and ForceAttemptHTTP2 is false -- the state this package creates by
// attaching a CA pool or InsecureSkipVerify to the clone. Such a transport
// negotiates h2 and then writes HTTP/1.1 framing, which an HTTP/2 server rejects.
//
// Only a transport that stated no protocol intent is repaired. Protocols and
// TLSNextProto are how a caller states one, so either being set reports false
// even when the transport does advertise an h2 it cannot speak: that combination
// is the caller's own, it behaves the same whether or not this package clones the
// transport, and honoring the stated intent matters more than repairing a
// mismatch this package did not create. A transport that does not advertise h2,
// or that already forces HTTP/2, is consistent as it stands and also reports
// false.
//
// tr must have a non-nil TLSClientConfig, which [cloneForTLS] guarantees for
// every transport this package repairs.
func shouldForceH2(tr *http.Transport) bool {
	if tr.ForceAttemptHTTP2 || tr.Protocols != nil || tr.TLSNextProto != nil {
		return false
	}
	return slices.Contains(tr.TLSClientConfig.NextProtos, "h2")
}

// cloneForTLS type-asserts rt to *http.Transport and returns a clone with a
// non-nil TLSClientConfig, ready for a TLS setting to attach without mutating
// the caller's value. setting names the field being applied, for the error when
// rt is not an *http.Transport.
func cloneForTLS(rt http.RoundTripper, setting string) (*http.Transport, error) {
	httpTransport, ok := rt.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unable to set %s for transport of type %T", setting, rt)
	}

	httpTransport = httpTransport.Clone()
	if httpTransport.TLSClientConfig == nil {
		httpTransport.TLSClientConfig = &tls.Config{}
	}

	return httpTransport, nil
}

const (
	// DefaultMaxIdleConns is the idle connection limit across all hosts on the
	// default transport.
	DefaultMaxIdleConns = 4096

	// DefaultMaxIdleConnsPerHost is the idle connection limit for one node on the
	// default transport. net/http keeps only 2, which makes a concurrent caller
	// open and close a connection on most requests; a client fanning out across
	// nodes needs a deeper pool.
	DefaultMaxIdleConnsPerHost = 64
)

// newDefaultTransport returns a clone of http.DefaultTransport sized for a
// client that fans out across many nodes. The clone keeps http.DefaultTransport
// itself unmodified, since other packages share it.
func newDefaultTransport() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return http.DefaultTransport
	}

	tr := base.Clone()
	tr.MaxIdleConns = DefaultMaxIdleConns
	tr.MaxIdleConnsPerHost = DefaultMaxIdleConnsPerHost

	return tr
}

// New creates new transport client.
func New(cfg Config) (*Transport, error) {
	getenv := cfg.lookupEnv
	if getenv == nil {
		getenv = os.LookupEnv
	}

	// Validate the compressor first, before any clone or goroutine exists, so a
	// broken one fails here rather than on its first request.
	if cfg.Compressor != nil && cfg.CompressorTable != nil {
		return nil, errors.New("opensearchtransport: Compressor and CompressorTable are both set; use one")
	}
	var (
		compressor *requestCompressor
		table      *compressorTable
		err        error
	)
	if cfg.CompressorTable != nil {
		compressor, err = newRequestCompressor(None())
		if err == nil {
			table, err = newCompressorTable(cfg.CompressorTable)
		}
	} else {
		compressor, err = newRequestCompressor(resolveCompressor(cfg.Compressor, cfg.CompressRequestBody))
	}
	if err != nil {
		return nil, err
	}
	var compressMinBytes int64
	switch {
	case cfg.CompressMinBytes == 0:
		compressMinBytes = defaultCompressMinBytes
	case cfg.CompressMinBytes > 0:
		compressMinBytes = int64(cfg.CompressMinBytes)
	}

	// customTransport records that the caller supplied their own Transport. When
	// false, we built one from http.DefaultTransport and may safely install the
	// DNS-cache dialer on it later (after the root context exists). This package
	// never modifies a caller-supplied Transport's configuration itself; TLS
	// settings (CACert, InsecureSkipVerify) are attached to a clone instead.
	// Cloning is not free of side effects, though: Clone fires the original's
	// nextProtoOnce, so a caller's own Transport can come back from New with its
	// TLSClientConfig and TLSNextProto populated even though it was never
	// reassigned.
	customTransport := cfg.Transport != nil
	if cfg.Transport == nil {
		cfg.Transport = newDefaultTransport()
	}

	// tlsClone is the clone a TLS branch below installed, and stays nil when
	// nothing was cloned, so the HTTP/2 repair acts only on a value this function
	// owns.
	var tlsClone *http.Transport

	if cfg.CACert != nil {
		httpTransport, err := cloneForTLS(cfg.Transport, "CA certificate")
		if err != nil {
			return nil, err
		}

		httpTransport.TLSClientConfig.RootCAs = x509.NewCertPool()

		if ok := httpTransport.TLSClientConfig.RootCAs.AppendCertsFromPEM(cfg.CACert); !ok {
			return nil, errors.New("unable to add CA certificate")
		}

		tlsClone = httpTransport
		cfg.Transport = httpTransport
	}

	if cfg.InsecureSkipVerify {
		httpTransport, err := cloneForTLS(cfg.Transport, "InsecureSkipVerify")
		if err != nil {
			return nil, err
		}

		httpTransport.TLSClientConfig.InsecureSkipVerify = true

		tlsClone = httpTransport
		cfg.Transport = httpTransport
	}

	// Attaching a TLS setting above is what leaves the clone advertising an h2 it
	// cannot speak, so the repair belongs here, after both branches and before the
	// DNS-cache dialer is installed further down, which clones again and inherits
	// the flag.
	if tlsClone != nil && shouldForceH2(tlsClone) {
		tlsClone.ForceAttemptHTTP2 = true
	}

	if len(cfg.RetryOnStatus) == 0 && cfg.RetryOnStatus == nil {
		cfg.RetryOnStatus = []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}
	}

	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = defaultMaxRetries
	}

	if cfg.RetryBackoff == nil {
		cfg.RetryBackoff = jitteredRetryBackoff
	}

	switch {
	case cfg.RetryBudget == 0:
		cfg.RetryBudget = defaultRetryBudget
	case cfg.RetryBudget < 0:
		cfg.RetryBudget = 0
	}

	if cfg.DiscoveryHealthCheckRetries == 0 {
		cfg.DiscoveryHealthCheckRetries = 3
	}

	// RequestTimeout: 0 = no per-attempt timeout (default), >0 = explicit.
	// OPENSEARCH_GO_REQUEST_TIMEOUT: time.ParseDuration format, integer seconds, or float seconds.
	requestTimeout := cfg.RequestTimeout
	if envVal, ok := getenv(envvars.RequestTimeout); ok && envVal != "" {
		if d, ok := parseDuration(envVal); ok {
			requestTimeout = d
		}
	}

	// VerifyDeadAfter: 0 = default, <0 = disabled, >0 = explicit.
	// OPENSEARCH_GO_VERIFY_DEAD_AFTER overrides the programmatic value: bool
	// true = default, false = disabled, otherwise a duration string. An
	// unparseable env value is ignored (the programmatic/default value stands).
	verifyDeadAfter := cfg.VerifyDeadAfter
	switch {
	case verifyDeadAfter == 0:
		verifyDeadAfter = envvars.VerifyDeadAfterDefault
	case verifyDeadAfter < 0:
		verifyDeadAfter = 0
	}
	if envVal, ok := getenv(envvars.VerifyDeadAfter); ok && envVal != "" {
		if d, err := envvars.ParseVerifyDeadAfter(envVal); err == nil {
			verifyDeadAfter = d
		}
	}

	// Set health check defaults using the 0=default, <0=disable, >0=explicit pattern
	var healthCheckTimeout time.Duration
	var healthCheckMaxRetries int
	var healthCheckJitter float64

	switch {
	case cfg.HealthCheckTimeout == 0:
		healthCheckTimeout = defaultHealthCheckTimeout
	case cfg.HealthCheckTimeout < 0:
		healthCheckTimeout = 0
	default:
		healthCheckTimeout = cfg.HealthCheckTimeout
	}

	switch {
	case cfg.HealthCheckMaxRetries == 0:
		healthCheckMaxRetries = defaultHealthCheckMaxRetries
	case cfg.HealthCheckMaxRetries < 0:
		healthCheckMaxRetries = 0
	default:
		healthCheckMaxRetries = cfg.HealthCheckMaxRetries
	}

	switch {
	case cfg.HealthCheckJitter == 0.0:
		healthCheckJitter = defaultRetryJitter
	case cfg.HealthCheckJitter < 0.0:
		healthCheckJitter = 0.0
	default:
		healthCheckJitter = cfg.HealthCheckJitter
	}

	// Set resurrection timeout defaults using the 0=default, >0=explicit pattern
	var resurrectTimeoutInitial time.Duration
	var resurrectTimeoutMax time.Duration
	var resurrectTimeoutFactorCutoff int
	var minimumResurrectTimeout time.Duration
	var jitterScale float64

	if cfg.ResurrectTimeoutInitial == 0 {
		resurrectTimeoutInitial = defaultResurrectTimeoutInitial
	} else {
		resurrectTimeoutInitial = cfg.ResurrectTimeoutInitial
	}

	if cfg.ResurrectTimeoutMax == 0 {
		resurrectTimeoutMax = defaultResurrectTimeoutMax
	} else {
		resurrectTimeoutMax = cfg.ResurrectTimeoutMax
	}

	if cfg.ResurrectTimeoutFactorCutoff == 0 {
		resurrectTimeoutFactorCutoff = defaultResurrectTimeoutFactorCutoff
	} else {
		resurrectTimeoutFactorCutoff = cfg.ResurrectTimeoutFactorCutoff
	}

	if cfg.MinimumResurrectTimeout == 0 {
		minimumResurrectTimeout = defaultMinimumResurrectTimeout
	} else {
		minimumResurrectTimeout = cfg.MinimumResurrectTimeout
	}

	if cfg.JitterScale == 0.0 {
		jitterScale = defaultJitterScale
	} else {
		jitterScale = cfg.JitterScale
	}

	// Derive capacity model from defaultServerCoreCount.
	// Auto-discovery will update these when /_nodes/_local/http,os returns allocated_processors.
	serverCoreCount := defaultServerCoreCount
	serverMaxNewConnsPerSec := float64(serverCoreCount) * serverMaxNewConnsPerSecMultiplier
	clientsPerServer := float64(serverCoreCount)
	healthCheckRate := float64(serverCoreCount) * healthCheckRateMultiplier

	// Set cluster health retry default
	var maxRetryClusterHealth time.Duration
	switch {
	case cfg.MaxRetryClusterHealth == 0:
		maxRetryClusterHealth = defaultMaxRetryClusterHealth
	case cfg.MaxRetryClusterHealth < 0:
		maxRetryClusterHealth = 0
	default:
		maxRetryClusterHealth = cfg.MaxRetryClusterHealth
	}

	if cfg.MinHealthyConnections == 0 {
		cfg.MinHealthyConnections = 1
	}

	// Node stats / load shedding defaults
	//
	// Resolution order for each setting:
	//   1. Environment variable (operator override)
	//   2. Config struct value (programmatic)
	//   3. Built-in default constant
	//
	// NodeStatsInterval: 0 = auto-derive from cluster size, >0 = explicit, <0 = disabled.
	// OPENSEARCH_GO_NODE_STATS_INTERVAL: time.ParseDuration format or integer seconds.
	// 0 or unset = no override, <0 = disabled.
	nodeStatsInterval := cfg.NodeStatsInterval
	nodeStatsIntervalAuto := false
	if envVal, ok := getenv(envvars.NodeStatsInterval); ok && envVal != "" {
		if d, ok := parseDuration(envVal); ok {
			nodeStatsInterval = d
		}
	}
	switch {
	case nodeStatsInterval == 0:
		// Auto-derive initial value from cluster size; scheduleNodeStats will recalculate.
		nodeStatsInterval = defaultNodeStatsIntervalMin
		nodeStatsIntervalAuto = true
	case nodeStatsInterval < 0:
		nodeStatsInterval = 0 // disabled
	}

	// OverloadedHeapThreshold: 0 = use default, >0 = explicit.
	// OPENSEARCH_GO_OVERLOADED_HEAP_THRESHOLD: integer 0-100.
	overloadedHeapThreshold := cfg.OverloadedHeapThreshold
	if envVal, ok := getenv(envvars.OverloadedHeapThreshold); ok && envVal != "" {
		if v, err := strconv.Atoi(envVal); err == nil {
			overloadedHeapThreshold = v
		}
	}
	if overloadedHeapThreshold == 0 {
		overloadedHeapThreshold = defaultOverloadedHeapThreshold
	}

	// OverloadedBreakerRatio: 0.0 = use default, >0.0 = explicit.
	// OPENSEARCH_GO_OVERLOADED_BREAKER_RATIO: float 0.0-1.0.
	overloadedBreakerRatio := cfg.OverloadedBreakerRatio
	if envVal, ok := getenv(envvars.OverloadedBreakerRatio); ok && envVal != "" {
		if v, err := strconv.ParseFloat(envVal, 64); err == nil && v > 0.0 && v <= 1.0 {
			overloadedBreakerRatio = v
		}
	}
	if overloadedBreakerRatio == 0.0 {
		overloadedBreakerRatio = defaultOverloadedBreakerRatio
	}

	// Standby pool configuration
	//
	// Resolution order for each setting:
	//   1. Environment variable (operator override)
	//   2. Config struct value (programmatic)
	//   3. Built-in default constant
	//
	// ActiveListCap: 0 = auto-derive, >0 = explicit cap, <0 = disabled.
	// OPENSEARCH_GO_ACTIVE_LIST_CAP: integer.
	activeListCap := cfg.ActiveListCap
	if envVal, ok := getenv(envvars.ActiveListCap); ok && envVal != "" {
		if v, err := strconv.Atoi(envVal); err == nil {
			activeListCap = v
		}
	}

	// Resolve activeListCapConfig: nil means auto-scale, non-nil means user-specified.
	var activeListCapConfig *int

	switch {
	case activeListCap == 0:
		// Auto-derive initial value from server capacity model. activeListCapConfig
		// stays nil so discovery can recalculate as the cluster resizes.
		if clientsPerServer > 0 {
			derived := serverMaxNewConnsPerSec * resurrectTimeoutInitial.Seconds() / clientsPerServer
			activeListCap = int(derived)
		}
	case activeListCap < 0:
		// Explicitly disabled -- store the resolved zero to prevent auto-scaling.
		activeListCapConfig = new(0)
		activeListCap = 0
	default:
		// Explicit positive value -- store it.
		explicit := activeListCap
		activeListCapConfig = &explicit
	}

	// StandbyRotationInterval: 0 = use DiscoverNodesInterval, >0 = explicit, <0 = disabled.
	// OPENSEARCH_GO_STANDBY_ROTATION_INTERVAL: time.ParseDuration format or integer seconds.
	standbyRotationInterval := cfg.StandbyRotationInterval
	if envVal, ok := getenv(envvars.StandbyRotationInterval); ok && envVal != "" {
		if d, ok := parseDuration(envVal); ok {
			standbyRotationInterval = d
		}
	}

	// StandbyRotationCount: 0 = use default (1), >0 = explicit.
	// OPENSEARCH_GO_STANDBY_ROTATION_COUNT: integer.
	standbyRotationCount := cfg.StandbyRotationCount
	if envVal, ok := getenv(envvars.StandbyRotationCount); ok && envVal != "" {
		if v, err := strconv.Atoi(envVal); err == nil && v > 0 {
			standbyRotationCount = v
		}
	}
	if standbyRotationCount == 0 {
		standbyRotationCount = defaultStandbyRotationCount
	}

	// StandbyPromotionChecks: 0 = use default, >0 = explicit.
	// OPENSEARCH_GO_STANDBY_PROMOTION_CHECKS: integer.
	standbyPromotionChecks := int64(cfg.StandbyPromotionChecks)
	if envVal, ok := getenv(envvars.StandbyPromotionChecks); ok && envVal != "" {
		if v, err := strconv.Atoi(envVal); err == nil && v > 0 {
			standbyPromotionChecks = int64(v)
		}
	}
	if standbyPromotionChecks == 0 {
		standbyPromotionChecks = defaultStandbyPromotionChecks
	}

	conns := make([]*Connection, len(cfg.URLs))
	for idx, u := range cfg.URLs {
		conn := &Connection{URL: u, URLString: u.String(), hostPort: hostPrefixOf(u), seed: true}
		conn.estLoad.clock = realClock{}
		conn.weight.Store(1)
		// Seeds are user-asserted and always a viable routing/zombie candidate.
		conn.setLifecycleBit(lcViable) //nolint:errcheck // fresh conn; only errLifecycleNoop possible
		conns[idx] = conn
	}

	// Always derive a child context so that:
	// 1. Close() can cancel pollers via cancelFunc regardless of what the user passed
	// 2. If the user's parent context is cancelled (e.g. t.Context() in tests),
	//    the child is automatically cancelled, stopping all background goroutines
	parent := cfg.Context
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)

	// cancel() must run on every early-return error path after this point,
	// otherwise the DNS-refresh goroutine + ticker bound to ctx leak for the
	// process lifetime. A success flag makes the cleanup transactional: the
	// defer cancels unless we reach the final successful return.
	var success bool
	defer func() {
		if !success {
			cancel()
		}
	}()

	// Per-request counters are recorded on the hot path; the detailed snapshot
	// (per-connection, per-policy, and router state) is assembled lazily when
	// Metrics is called. Created here (ahead of the Transport struct) so the
	// DNS-cache dialer below can record into it.
	clientMetrics := &metrics{}

	// Install the client-side DNS cache on the default transport. This is skipped
	// when the caller supplied their own Transport (we never modify it) and when
	// caching is disabled (DNSCacheRefresh < 0). The refresh goroutine is bound to
	// ctx, so Close cancels it. See newDialContextDNSCache for the serve-stale and
	// cache-sweep semantics.
	if !customTransport {
		settings := resolveDNSCacheSettings(getenv, cfg.DNSCacheRefresh, cfg.DNSDialTimeout, cfg.DNSKeepAlive, cfg.DNSTimeout)
		if settings.refresh > 0 {
			if httpTransport, ok := cfg.Transport.(*http.Transport); ok {
				httpTransport = httpTransport.Clone()
				httpTransport.DialContext = newDialContextDNSCache(ctx, settings, &dnscache.Resolver{}, clientMetrics)
				cfg.Transport = httpTransport
			}
		}
	}

	router := cfg.Router
	if router == nil && !envvars.FalsyFrom(getenv, envRouter) {
		opts := []RouterOption{withLookupEnv(getenv)}
		if cfg.ShardCostConfig != "" {
			opts = append(opts, WithShardCosts(cfg.ShardCostConfig))
		}
		var newErr error
		router, newErr = NewDefaultRouter(opts...)
		if newErr != nil {
			return nil, newErr
		}
	}

	// DiscoverNodesInterval: 0 = default, <0 = disabled, >0 = explicit. The
	// default is 30s with a router and disabled without one: nothing reads
	// shard placement without a router, and periodic discovery would swap
	// the seed URLs for node addresses that a client behind a load balancer
	// may not reach. A resolved interval of 0 means the loop does not run.
	var discoverNodesInterval time.Duration
	switch {
	case cfg.DiscoverNodesInterval < 0:
		discoverNodesInterval = 0 // disabled
	case cfg.DiscoverNodesInterval > 0:
		discoverNodesInterval = cfg.DiscoverNodesInterval
	case router != nil:
		discoverNodesInterval = defaultDiscoverNodesInterval
	default:
		discoverNodesInterval = 0 // disabled: no router
	}

	client := Transport{
		urls:     cfg.URLs,
		username: cfg.Username,
		password: cfg.Password,
		apiKey:   cfg.APIKey,
		header:   cfg.Header,

		signer: cfg.Signer,

		retryOnStatus:         cfg.RetryOnStatus,
		disableRetry:          cfg.DisableRetry,
		enableRetryOnTimeout:  cfg.EnableRetryOnTimeout,
		maxRetries:            cfg.MaxRetries,
		retryBackoff:          cfg.RetryBackoff,
		retryBudget:           cfg.RetryBudget,
		requestTimeout:        requestTimeout,
		discoverNodesInterval: discoverNodesInterval,
		verifyDeadAfter:       verifyDeadAfter,

		discoveryHealthCheckRetries: cfg.DiscoveryHealthCheckRetries,
		healthCheckTimeout:          healthCheckTimeout,
		healthCheckMaxRetries:       healthCheckMaxRetries,
		healthCheckJitter:           healthCheckJitter,

		resurrectTimeoutInitial:      resurrectTimeoutInitial,
		resurrectTimeoutMax:          resurrectTimeoutMax,
		resurrectTimeoutFactorCutoff: resurrectTimeoutFactorCutoff,
		minimumResurrectTimeout:      minimumResurrectTimeout,
		rttRingSize:                  rttRingSizeFor(discoverNodesInterval, resurrectTimeoutInitial),
		jitterScale:                  jitterScale,
		serverMaxNewConnsPerSec:      serverMaxNewConnsPerSec,
		clientsPerServer:             clientsPerServer,
		healthCheckRate:              healthCheckRate,
		maxRetryClusterHealth:        maxRetryClusterHealth,
		healthCheckRequestModifier:   cfg.HealthCheckRequestModifier,

		// Connection pool configuration
		minHealthyConnections: cfg.MinHealthyConnections,
		skipConnectionShuffle: cfg.SkipConnectionShuffle,

		// Standby pool configuration
		activeListCap:           activeListCap,
		activeListCapConfig:     activeListCapConfig,
		standbyRotationInterval: standbyRotationInterval,
		standbyRotationCount:    standbyRotationCount,
		standbyPromotionChecks:  standbyPromotionChecks,

		// Node stats and load shedding
		nodeStatsInterval:       nodeStatsInterval,
		nodeStatsIntervalAuto:   nodeStatsIntervalAuto,
		overloadedHeapThreshold: overloadedHeapThreshold,
		overloadedBreakerRatio:  overloadedBreakerRatio,

		compressor:       compressor,
		table:            table,
		compressMinBytes: compressMinBytes,
		readBufs:         make(chan *bytes.Buffer, readBufsKept),

		transport:  cfg.Transport,
		logger:     cfg.Logger,
		router:     router,
		classifier: cfg.OperationClassifier,
		selector:   cfg.Selector,
		poolFunc:   cfg.ConnectionPoolFunc,

		addressResolver:       cfg.AddressResolver,
		maxAddressResolvers:   cfg.MaxAddressResolvers,
		addressResolverRunner: cfg.AddressResolverRunner,

		ctx:        ctx,
		cancelFunc: cancel,
	}

	client.userAgent = initUserAgent()
	client.discoverMu.cond = sync.NewCond(&client.discoverMu)

	// Parse discovery feature config from environment variable.
	// Controls which server calls are made during the discovery cycle.
	if val, ok := getenv(envDiscoveryConfig); ok && val != "" {
		client.discoveryFeatures = parseDiscoveryConfig(val)
	}

	// Parse seed URL fallback config. Default: enabled (zero-value).
	if val, ok := getenv(envFallbackConfig); ok && val != "" {
		if b, err := strconv.ParseBool(val); err == nil && !b {
			client.seedFallbackDisabled = true
		}
	}

	// Build the seed URL fallback pool eagerly. This pool holds fresh copies
	// of the original seed URLs and is never modified by DiscoveryUpdate.
	// It serves as the absolute last resort when all router policies and
	// connection pools are exhausted.
	if !client.seedFallbackDisabled && len(cfg.URLs) > 0 {
		seedConns := make([]*Connection, len(cfg.URLs))
		for i, u := range cfg.URLs {
			conn := &Connection{URL: u, URLString: u.String(), hostPort: hostPrefixOf(u), seed: true}
			conn.estLoad.clock = realClock{}
			conn.weight.Store(1)
			conn.mu.Lock()
			conn.casLifecycle(conn.loadConnState(), 0, lcActive|lcViable, lcUnknown|lcStandby) //nolint:errcheck // lock held
			conn.mu.Unlock()
			seedConns[i] = conn
		}

		// seed-fallback has no demotion path (it lives in c.seedFallbackPool, not
		// c.mu.connectionPool), so it doesn't need its own cancel func -- its
		// goroutines are cleaned up transitively when Transport.Close() cancels the
		// root context.
		seedPool := &multiServerPool{
			name:                         "seed-fallback",
			ctx:                          ctx,
			resurrectTimeoutInitial:      resurrectTimeoutInitial,
			resurrectTimeoutMax:          resurrectTimeoutMax,
			resurrectTimeoutFactorCutoff: resurrectTimeoutFactorCutoff,
			minimumResurrectTimeout:      minimumResurrectTimeout,
			jitterScale:                  jitterScale,
			serverMaxNewConnsPerSec:      serverMaxNewConnsPerSec,
			clientsPerServer:             clientsPerServer,
		}
		seedPool.mu.ready = seedConns
		seedPool.mu.activeCount = len(seedConns)
		seedPool.mu.dead = []*Connection{}
		seedPool.mu.members = make(map[*Connection]struct{}, len(seedConns))
		for _, conn := range seedConns {
			seedPool.mu.members[conn] = struct{}{}
		}
		client.seedFallbackPool = seedPool
	}

	// Store observer for connection lifecycle notifications
	if cfg.Observer != nil {
		client.observer.Store(&cfg.Observer)
	}

	// Set health check function - use configured one or default to built-in health check
	if cfg.HealthCheck != nil {
		client.healthCheck = cfg.HealthCheck
	} else {
		client.healthCheck = client.DefaultHealthCheck
	}

	// Shuffle connections for load distribution unless disabled
	if !client.skipConnectionShuffle && len(conns) > 1 {
		//nolint:gosec // G404: load distribution, not security
		rand.Shuffle(len(conns), func(i, j int) {
			conns[i], conns[j] = conns[j], conns[i]
		})
	}

	if client.poolFunc != nil {
		client.mu.connectionPool = client.poolFunc(slices.Clone(conns), cfg.Selector)
	} else {
		// Use client-configured timeout settings for the main connection pool
		if len(conns) == 1 {
			client.mu.connectionPool = newSingleServerPool(conns[0], nil)
		} else {
			poolCtx, poolCancel := context.WithCancel(ctx)
			pool := &multiServerPool{
				name:                         "client",
				ctx:                          poolCtx,
				cancel:                       poolCancel,
				resurrectTimeoutInitial:      resurrectTimeoutInitial,
				resurrectTimeoutMax:          resurrectTimeoutMax,
				resurrectTimeoutFactorCutoff: resurrectTimeoutFactorCutoff,
				minimumResurrectTimeout:      minimumResurrectTimeout,
				jitterScale:                  jitterScale,
				serverMaxNewConnsPerSec:      serverMaxNewConnsPerSec,
				clientsPerServer:             clientsPerServer,
				activeListCapConfig:          activeListCapConfig,
				standbyPromotionChecks:       standbyPromotionChecks,
			}
			pool.mu.activeListCap = activeListCap
			// Initialize all connections as active with proper state.
			for _, conn := range conns {
				conn.mu.Lock()
				conn.casLifecycle(conn.loadConnState(), 0, lcActive, lcUnknown|lcStandby) //nolint:errcheck // lock held; only errLifecycleNoop possible
				conn.mu.Unlock()
			}
			pool.mu.ready = slices.Clone(conns) // See multiServerPool.mu.ready; New keeps reading conns.
			pool.mu.activeCount = len(conns)
			pool.mu.dead = []*Connection{}
			pool.mu.members = make(map[*Connection]struct{}, max(len(conns), defaultMembersCapacity))
			for _, conn := range conns {
				pool.mu.members[conn] = struct{}{}
			}

			// Enforce the active list cap: moves overflow connections to standby.
			pool.enforceActiveCapWithLock()

			client.mu.connectionPool = pool
		}
	}

	// Set up health check function for pools that support it
	if pool, ok := client.mu.connectionPool.(*multiServerPool); ok {
		pool.mu.Lock()
		pool.mu.healthCheck = client.healthCheck
		if client.router != nil {
			pool.mu.onResurrected = client.syncRouterAfterResurrect
		}
		pool.mu.Unlock()
		if obs := client.observer.Load(); obs != nil {
			pool.observer.Store(obs)
		}
	}

	// Set health check on the seed fallback pool so resurrection works.
	if client.seedFallbackPool != nil {
		client.seedFallbackPool.mu.Lock()
		client.seedFallbackPool.mu.healthCheck = client.healthCheck
		client.seedFallbackPool.mu.Unlock()
	}

	if dl := resolveDebugLogger(cfg); dl != nil {
		storeDebugLogger(dl)
	}

	// Per-request counters are recorded on the hot path; the detailed snapshot
	// (per-connection, per-policy, and router state) is assembled lazily when
	// Metrics is called.
	client.metrics = clientMetrics

	// Wire metrics into the built-in pools. A custom ConnectionPoolFunc may
	// return neither type; that is legitimate, so the assertion is a no-op on
	// mismatch rather than an error.
	if len(conns) == 1 {
		// Single node - assign metrics to connection pool
		if pool, ok := client.mu.connectionPool.(*singleServerPool); ok {
			pool.metrics = client.metrics
		}
	} else {
		// Multi-node - assign metrics to status connection pool
		if pool, ok := client.mu.connectionPool.(*multiServerPool); ok {
			pool.metrics = client.metrics
		}
	}

	if client.discoverNodesInterval > 0 {
		go client.discoveryLoop()
	}

	// Configure policy settings for all policies in the router
	if client.router != nil {
		config := policyConfig{
			ctx:                          client.ctx,
			resurrectTimeoutInitial:      client.resurrectTimeoutInitial,
			resurrectTimeoutMax:          client.resurrectTimeoutMax,
			resurrectTimeoutFactorCutoff: client.resurrectTimeoutFactorCutoff,
			minimumResurrectTimeout:      client.minimumResurrectTimeout,
			jitterScale:                  client.jitterScale,
			serverMaxNewConnsPerSec:      client.serverMaxNewConnsPerSec,
			clientsPerServer:             client.clientsPerServer,
			healthCheck:                  client.healthCheck,
			observer:                     client.observer.Load(),
			poolInfoReady:                &client.poolInfoReady,
			clusterSearchCwnd:            &client.clusterSearch.cwnd,
			clusterCoord:                 &client.clusterCoord,
			activeListCap:                client.activeListCapConfig,
			standbyPromotionChecks:       client.standbyPromotionChecks,
			metrics:                      client.metrics,
		}
		// Use type assertion to check if the router (which is a Policy) implements policyConfigurable
		if configurablePolicy, ok := client.router.(policyConfigurable); ok {
			if err := configurablePolicy.configurePolicySettings(config); err != nil {
				return nil, fmt.Errorf("failed to configure policy settings: %w", err)
			}
		}

		// Apply environment variable overrides (OPENSEARCH_GO_POLICY_*) before
		// the first DiscoveryUpdate so that force-disabled policies never
		// accumulate connections.
		if routerPolicy, ok := client.router.(Policy); ok {
			if overrides := parsePolicyOverrides(getenv); len(overrides) > 0 {
				applyPolicyOverrides(routerPolicy, overrides)
			}
			// OPENSEARCH_GO_POLICY_DUMP prints the policy tree ("DOM") so an
			// operator can see the exact node paths to target with
			// OPENSEARCH_GO_POLICY_* matchers. Debug-gated: emits only when a
			// debug logger is installed (OPENSEARCH_GO_LOG=debug).
			if envvars.Truthy(envvars.PolicyDump) {
				dumpPolicyTreeIfDebug(routerPolicy)
			}
		}

		// Initialize router with seed URLs immediately (without blocking)
		// Add all connections to the router first - they'll start in dead/zombie state
		if err := client.router.DiscoveryUpdate(conns, nil, nil); err != nil {
			return nil, fmt.Errorf("failed to initialize router with seed connections: %w", err)
		}

		// Launch async health checks on seed URLs in parallel
		// First successful connection will allow requests immediately
		// Discovery will be handled by DiscoverNodesOnStart if configured
		go func() {
			ctx, cancel := client.healthCheckContext(client.ctx)
			defer cancel()

			// Use errgroup to manage parallel health checks
			// First success cancels the context, stopping other checks
			g, gctx := errgroup.WithContext(ctx)

			for _, conn := range conns {
				g.Go(func() error {
					// Health check the connection
					if err := conn.healthCheck(gctx, client.healthCheck); err != nil {
						return err // Health check failed
					}

					// Health check succeeded - mark as healthy and cancel others
					// DiscoverNodesOnStart will handle discovery if configured
					client.router.OnSuccess(conn)
					cancel()
					return nil
				})
			}

			// Wait for first success (nil error) or all to fail
			g.Wait() //nolint:errcheck // best-effort parallel health check; individual errors handled per-goroutine
		}()
	}

	// Start node stats poller for load shedding if configured.
	// Gated by OPENSEARCH_GO_DISCOVERY_CONFIG=-node_stats.
	if client.nodeStatsInterval > 0 && client.discoveryFeatures.nodeStatsEnabled() {
		client.scheduleNodeStats()
	}

	// Start periodic cluster health refresh for ready connections if configured
	if client.healthCheckRate > 0 {
		client.scheduleClusterHealthRefresh()
	}

	success = true
	return &client, nil
}

// Close cancels background operations and cleans up resources.
// The discovery loop goroutine exits when the context is cancelled.
//
//nolint:unparam // Returns error to satisfy io.Closer interface; CloseIdleConnections() is void
func (tr *Transport) Close() error {
	if tr.cancelFunc != nil {
		tr.cancelFunc()
	}

	// Close idle connections if the transport supports it
	if transport, ok := tr.transport.(interface{ CloseIdleConnections() }); ok {
		transport.CloseIdleConnections()
	}

	return nil
}

// streamResult carries the timing the stream core measured for the final
// round-trip attempt, so Stream and Request can build response events without
// the core needing to know which event to fire. All fields describe the last
// attempt; they are zero when no round trip occurred (hard transport failure).
type streamResult struct {
	attempt     int           // zero-based index of the final attempt
	ttfb        time.Duration // time-to-first-byte: send until RoundTrip returned
	sendStart   time.Time     // when the final attempt was sent
	poolName    string        // pool that dispatched the final attempt (from hop.PoolName)
	hostPort    string        // "scheme://host[:port]" of the node contacted (from conn.hostPort)
	routeName   string        // classified operation name (captured pre-rewrite)
	index       string        // target index extracted from the path (captured pre-rewrite)
	escapedPath string        // URL-escaped request path as supplied (captured pre-rewrite)
	bodyBytes   int64         // bytes of response body a buffered attempt read, partial on a failed read

	// ctx is the request context after OnRequestStart runs, handed back to the
	// caller's response-hook fire site so a tracer's span-carrying context
	// reaches OnRequestResponse/OnStreamResponse. It is not retained past the
	// request.
	ctx context.Context //nolint:containedctx // request-scoped, handed back to the caller, not stored

	// sentReq is the request as actually put on the wire by the most recent
	// attempt, recorded by whichever path sent it. stream reports its URL when
	// wrapping an error, so the failure names the node it came from rather than
	// the bare path the caller supplied.
	sentReq *http.Request
}

// Stream executes the request and returns the raw [http.Response] unread. The
// caller owns the body and must close it; Stream neither reads nor closes it.
// Use Stream to forward bytes downstream without interpreting them, relaying a
// response to another client.
//
// Stream resolves the request to the selected backend and applies retry,
// signing, header injection, request-body compression, metrics, and seed URL
// fallback. Each attempt operates on its own copy of req, so signing, retry, and
// routing see the resolved address while the caller's req is left unmodified.
// Read the node actually contacted from the observer's request/response event.
//
// A hard transport failure returns a nil response and an error. A partial
// failure returns the response together with an error, such as a context
// cancellation during retry backoff after a retryable status. Callers
// distinguish the two by testing resp == nil, not err != nil.
//
// For typed, decoded results where the SDK owns the body, use
// [github.com/opensearch-project/opensearch-go/v5.Execute] instead.
func (tr *Transport) Stream(req *http.Request) (*http.Response, error) {
	res, sr, err := tr.stream(req, bodyStreamed)

	// Fire the streaming response event (time-to-first-byte, Content-Length
	// header) only when an observer is registered, so a request without one
	// incurs no extra work.
	if obs := observerFromAtomic(&tr.observer); obs != nil {
		statusCode, contentLength := 0, int64(-1)
		if res != nil {
			statusCode = res.StatusCode
			contentLength = res.ContentLength
		}
		obs.OnStreamResponse(sr.ctx, StreamResponseEvent{
			ResponseEvent: ResponseEvent{
				Request:    newRequestEvent(req, sr),
				StatusCode: statusCode,
				Err:        err,
			},
			Duration:      sr.ttfb,
			ContentLength: contentLength,
		})
	}

	return res, err
}

// Request executes the request, then reads and buffers the entire response body
// before returning. The returned body is an [io.NopCloser] over the buffered
// bytes, so the connection is already drained and back in the pool; callers may
// read it without a network round trip and closing it is a formality. Request
// fires OnRequestResponse with the full-read duration and the exact number of
// body bytes read.
//
// Unlike [net/http.Client.Do], Request buffers the body rather than returning a
// live stream. Use [Transport.Stream] when you need the raw, unread body for
// incremental forwarding.
//
// A hard transport failure returns a nil response and an error. A partial
// failure returns the buffered response together with an error, such as
// [ErrResponseBodyRead] when the body read fails. Callers distinguish the two
// by testing resp == nil, not err != nil.
//
// Reading the body is part of each attempt, so the per-attempt RequestTimeout
// covers it and a failed read counts against the node that served it: the node
// is reported failed, not successful. A read that fails the way a round trip
// is retried for (a dropped connection or EOF, a network error, an HTTP/2
// stream reset, or a timeout with EnableRetryOnTimeout) is retried within
// MaxRetries, unless DisableRetry is set, when the operation is a read such as
// a search; another read error, such as a corrupt compressed body, is not
// retried. The read failure by itself never causes a write or a scroll to be
// replayed, since the node may already have applied the write or advanced the
// cursor; a status in RetryOnStatus, or 429, is still retried as for any
// request. A caller cancellation or deadline during the read is neither
// retried nor held against the node. When the read is not retried, or the
// attempts are exhausted, the buffered partial response is returned with an
// error matching [ErrResponseBodyRead] and the read's cause.
func (tr *Transport) Request(req *http.Request) (*http.Response, error) {
	res, sr, err := tr.stream(req, bodyBuffered)

	// stream buffered the body, so the connection is already back in the pool.
	// sr.bodyBytes is the final round trip's count. It is stale only when the
	// loop ended before a round trip, which also leaves res nil.
	var n int64
	if res != nil {
		n = sr.bodyBytes
	}

	// Fire the buffered response event (full-read duration, exact byte count)
	// only when an observer is registered.
	if obs := observerFromAtomic(&tr.observer); obs != nil {
		statusCode := 0
		if res != nil {
			statusCode = res.StatusCode
		}
		// sendStart is zero when no round trip occurred (hard transport
		// failure); report a zero duration rather than time since the epoch.
		var dur time.Duration
		if !sr.sendStart.IsZero() {
			dur = time.Since(sr.sendStart)
		}
		obs.OnRequestResponse(sr.ctx, RequestResponseEvent{
			ResponseEvent: ResponseEvent{
				Request:    newRequestEvent(req, sr),
				StatusCode: statusCode,
				Err:        err,
			},
			Duration:      dur,
			ResponseBytes: n,
		})
	}

	return res, err
}

// maxPresizedBody bounds the buffer readResponseBody allocates from a response's
// Content-Length, so that a wrong or hostile header cannot make it allocate more
// than the body holds. A longer body is read as one of unknown length.
const maxPresizedBody = 64 << 20

// A Transport keeps at most readBufsKept buffers in readBufs, each of at most
// maxKeptReadBuf bytes: 1 MiB at most. A longer body is still read through a
// buffer and copied out, and the buffer is then dropped.
const (
	readBufsKept   = 4
	maxKeptReadBuf = 256 << 10
)

// readResponseBody reads res's body whole. When the response gives its body's
// length, the body is read into one buffer of that length, with room for
// bytes.Buffer's minimum read, where io.ReadAll starts at 512 bytes and grows by
// copying. A length that is wrong costs a regrowth, not a short read.
//
// A body of unknown length, such as a gzip response, which loses its length when
// the HTTP transport decompresses it, or a chunked one, is read into a buffer
// from readBufs that has grown to earlier bodies' size, and copied out at its own
// length: one allocation, where io.ReadAll's growth makes about twice the body's
// size in allocations. The buffers are a free list and not a sync.Pool, which
// drops what it holds after two garbage collections: a client decoding large
// responses collects often enough that most reads would find the pool empty.
//
// A response with no body, such as one to a HEAD request, whose Content-Length is
// the length the body would have had, is not read.
func (tr *Transport) readResponseBody(res *http.Response) ([]byte, error) {
	if res.Body == http.NoBody {
		return []byte{}, nil
	}
	n := res.ContentLength
	if n > 0 && n <= maxPresizedBody {
		var buf bytes.Buffer
		buf.Grow(int(n) + bytes.MinRead)
		_, err := buf.ReadFrom(res.Body)

		return buf.Bytes(), err
	}

	var buf *bytes.Buffer
	select {
	case buf = <-tr.readBufs:
	default:
		buf = new(bytes.Buffer)
	}
	_, err := buf.ReadFrom(res.Body)
	// Not nil for an empty body, as io.ReadAll returns: a nil body reads as no
	// body at all to Response.RawBody.
	body := append([]byte{}, buf.Bytes()...)
	if buf.Cap() <= maxKeptReadBuf {
		buf.Reset()
		select {
		case tr.readBufs <- buf:
		default:
		}
	}

	return body, err
}

// headerContentEncoding is the request header a Compressor sets and stream
// checks.
const headerContentEncoding = "Content-Encoding"

// stream is the shared transport core behind Stream and Request. It performs
// routing, signing, header injection, request-body compression, retry, metrics,
// and seed URL fallback, and returns the raw response alongside the timing of
// the final attempt. It does not fire observer events; the callers own that.
//
// mode says who reads the response body; see [bodyMode]. With bodyBuffered a
// failed read goes through the same failure and retry handling as a failed
// RoundTrip, and the returned body is already buffered (a body-logging logger
// may replace it).
func (tr *Transport) stream(req *http.Request, mode bodyMode) (*http.Response, streamResult, error) {
	var (
		res *http.Response
		err error
		sr  streamResult
	)

	if tr.metrics != nil {
		tr.metrics.requests.Add(1)
	}

	// Update request
	tr.setReqUserAgent(req)
	// Decide before the global headers merge in; see Config.Compressor.
	compress := (tr.compressor.encoding != "" || tr.table != nil) &&
		!slices.ContainsFunc(req.Header.Values(headerContentEncoding), func(v string) bool { return v != "" })
	tr.setReqGlobalHeader(req)

	// Capture request identity while req.URL is still the pristine caller input
	// (before setReqURL rewrites it to the selected backend and prepends any
	// connection base path). Done once per request, only when an observer is
	// wired, so the no-observer path stays allocation-free.
	sr.ctx = req.Context()
	if obs := observerFromAtomic(&tr.observer); obs != nil {
		sr.escapedPath = req.URL.EscapedPath()
		sr.routeName = tr.operationClassifier().Classify(req.Method, req.URL.Path).String()
		sr.index = extractIndexFromPath(req.URL.Path)

		// Give the observer a chance to open a per-request span (or otherwise
		// derive request-scoped context) before the first round trip. The
		// returned context flows into every attempt and back to the response
		// hooks via sr.ctx. Base returns ctx unchanged, so a non-tracing observer
		// allocates nothing here.
		startEvent := RequestEvent{
			Method:       req.Method,
			Path:         sr.escapedPath,
			RouteName:    sr.routeName,
			Index:        sr.index,
			RequestBytes: req.ContentLength,
		}
		if ctx := obs.OnRequestStart(req.Context(), startEvent); ctx != req.Context() {
			req = req.WithContext(ctx)
			sr.ctx = ctx
		}
	}

	// compressed is set when there is a CompressorTable: each attempt then
	// encodes with the Compressor the table resolves to.
	var compressed *compressedBody

	if req.Body != nil && req.Body != http.NoBody {
		origBody := req.Body
		size := req.ContentLength
		if br, ok := origBody.(bufbody.BufferedReader); ok {
			size = int64(br.Len())
		}
		// A body of unknown length is compressed; see Config.CompressMinBytes.
		compress = compress && (size <= 0 || size >= tr.compressMinBytes)
		switch {
		case compress && tr.table != nil:
			compressed = &compressedBody{tr: tr}
			if br, ok := origBody.(bufbody.BufferedReader); ok {
				// Already in memory: encode it where it is instead of copying it.
				// origBody is closed below, so keepAlive holds the body open until
				// the request returns.
				keepAlive := bufbody.Replay(br)
				defer func() { _ = keepAlive.Close() }()
				compressed.raw = func() io.ReadCloser { return bufbody.Replay(br) }
				compressed.size, compressed.keepAlive = size, keepAlive
				req.Body = keepAlive
			} else {
				raw, err := readBody(origBody, size)
				if err != nil {
					_ = origBody.Close()
					return nil, sr, fmt.Errorf("failed to read request body: %w", err)
				}
				compressed.raw = func() io.ReadCloser { return io.NopCloser(bytes.NewReader(raw)) }
				compressed.size = int64(len(raw))
				req.Body = compressed.raw()
			}
			req.GetBody = func() (io.ReadCloser, error) { return compressed.raw(), nil }
			req.ContentLength = compressed.size
		case compress:
			buf, err := tr.compressor.compress(origBody, size)
			if err != nil {
				_ = origBody.Close()
				return nil, sr, fmt.Errorf("failed to compress request body: %w", err)
			}

			req.GetBody = func() (io.ReadCloser, error) {
				// A new reader must be returned each time so that retries don't read from an already-consumed body.
				reader := bytes.NewReader(buf.Bytes())
				return io.NopCloser(reader), nil
			}
			//nolint:errcheck // error is always nil
			req.Body, _ = req.GetBody()

			req.Header.Set(headerContentEncoding, tr.compressor.encoding)
			req.ContentLength = int64(buf.Len())
		case req.GetBody == nil:
			if br, ok := origBody.(bufbody.BufferedReader); ok {
				// Already in memory: replay it as it is instead of copying it.
				req.GetBody = func() (io.ReadCloser, error) { return bufbody.Replay(br), nil }
				req.ContentLength = int64(br.Len())
			} else if !tr.disableRetry || (tr.logger != nil && tr.logger.RequestBodyEnabled()) {
				var buf bytes.Buffer
				if _, err := buf.ReadFrom(origBody); err != nil {
					_ = origBody.Close()
					return nil, sr, fmt.Errorf("failed to read request body: %w", err)
				}
				req.GetBody = func() (io.ReadCloser, error) {
					// Return a new reader each time
					reader := bytes.NewReader(buf.Bytes())
					return io.NopCloser(reader), nil
				}
				//nolint:errcheck // error is always nil
				req.Body, _ = req.GetBody()
			}
		}
		if req.Body != origBody {
			// RoundTrip closes the Body attached at send time, which is now a
			// NopCloser over the snapshot. Close the original so a file or
			// tracing wrapper is not leaked.
			_ = origBody.Close()
		}
	}

	// The error wrap below names the request actually put on the wire. Until an
	// attempt is sent there is nothing better to report than req.
	sr.sentReq = req

	// setReqURL prepends the selected node's base path and keeps no memory of
	// the original, so a retry cloned from the previous attempt would stack the
	// prefix (/prefix/prefix/_search). Capture the caller's path once and put it
	// back on each copy. Two string headers, no allocation.
	origPath, origRawPath := req.URL.Path, req.URL.RawPath

	// bodyOpen is set when the loop gives up before any attempt is sent, leaving
	// req.Body open for whatever runs next to send or close.
	var bodyOpen bool

	// retryDelay is the total of the delays before this request's retries so far,
	// which the retry budget bounds.
	var retryDelay time.Duration

	// attempts records the nodes this request failed on, for the router to route
	// each retry around; see routeAttempt. Created at the first failure.
	var attempts *routeAttempt

	for i := 0; i <= tr.maxRetries; i++ {
		// Retry from a copy, rebinding req so routing, the rest of the loop, and
		// the seed fallback after it all work on this attempt's request. Clone
		// deep-copies URL and Header, which is what a retry must not share: the
		// HTTP/2 transport encodes request headers on a goroutine it spawns
		// (internal/http2 roundTrip -> doRequest -> encodeRequestHeaders), and
		// that goroutine reads the URL and Header of the request it was handed. A
		// cancelled attempt returns here while that goroutine may still be
		// reading, so rewriting the request it holds is a data race. Cloning only
		// reads it, which is safe.
		//
		// The copy carries the previous attempt's prefixed path, so it needs the
		// caller path back before Route() classifies it. The first attempt needs
		// neither: nothing holds its request yet, and its path is still pristine,
		// so a request that succeeds first time never pays for the clone.
		if i > 0 {
			ctx := req.Context()
			if attempts != nil {
				ctx = withRouteAttempt(ctx, attempts)
			}
			req = req.Clone(ctx)
			restoreReqPath(req, origPath, origRawPath)
		}

		var (
			conn            *Connection
			poolName        string
			shouldRetry     bool
			shouldCloseBody bool
			adaptiveShards  int
			callerCanceled  bool
		)

		if pinned, pinnedPool := pinnedRequestNode(req.Context()); pinned != nil && i == 0 {
			// The caller chose the node: skip the router, keep everything else. The
			// request is accounted to the pin's pool only when the node has it
			// tracked, as the router would, so a transport that tracks no pools does
			// not start retrying a 429 on another node because of a pin.
			conn = pinned
			if tr.router != nil && conn.pools.get(pinnedPool) != nil {
				poolName = pinnedPool
			}
		} else if tr.router != nil {
			var hop NextHop
			hop, err = tr.router.Route(req.Context(), req)
			conn = hop.Conn
			poolName = hop.PoolName

			// Recorded here, applied to this attempt's own request below.
			// Injecting it into the caller's req would both mutate the caller's
			// value and race the HTTP/2 transport, which reads RawQuery through
			// URL.RequestURI when encoding headers -- on a goroutine that can
			// outlive a cancelled RoundTrip.
			adaptiveShards = hop.MaxConcurrentShardRequests
		} else {
			tr.mu.RLock()
			pool := tr.mu.connectionPool
			tr.mu.RUnlock()
			conn, err = pool.Next()
		}
		if err != nil {
			if tr.logger != nil {
				tr.logRoundTrip(req, nil, err, time.Time{}, time.Duration(0))
			}
			// Wrap the error for context. If all pools are exhausted
			// (ErrNoConnections), break to allow post-loop seed fallback.
			err = fmt.Errorf("cannot get connection: %w", err)
			if errors.Is(err, ErrNoConnections) {
				// No round-trip occurred this iteration -- clear any stale
				// response from a prior retryable status (e.g. 503 from the
				// previous attempt) so the documented (resp == nil signals
				// hard transport failure) invariant holds when seed fallback
				// is unavailable.
				res = nil
				// On the first attempt the body is still the caller's, open and
				// unsent. On a retry it is the previous attempt's, which the
				// round trip closed.
				bodyOpen = i == 0
				break
			}
			if i == 0 {
				// Nothing was sent, so the body is still open. On a retry it is
				// the previous attempt's, which the round trip closed.
				closeRequestBody(req)
			}
			return nil, sr, err
		}

		attemptReq := req

		// Inject adaptive max_concurrent_shard_requests when the routing layer
		// computed a value and the caller didn't already set one. This respects
		// explicit caller overrides.
		if adaptiveShards > 0 {
			appendAdaptiveConcurrency(attemptReq, adaptiveShards)
		}

		tr.setReqURL(conn.URL, attemptReq)
		tr.setReqAuth(conn.URL, attemptReq)
		sr.hostPort = conn.hostPort // node actually contacted, for the observer event
		sr.sentReq = attemptReq     // carries the node URL, for the error wrap

		// Clone copies the Body reference, so a retry needs a fresh reader from
		// GetBody rather than the already-consumed one.
		if !tr.disableRetry && i > 0 && attemptReq.Body != nil && attemptReq.Body != http.NoBody {
			body, err := attemptReq.GetBody()
			if err != nil {
				return nil, sr, fmt.Errorf("cannot get request body: %w", err)
			}
			attemptReq.Body = body
		}

		// Before signing, which covers the body and its headers.
		if compressed != nil {
			//nolint:contextcheck // the version probe outlives this request, so it runs on the transport's context
			if err := compressed.apply(attemptReq, conn); err != nil {
				return nil, sr, err
			}
		}

		if err = tr.signRequest(attemptReq); err != nil {
			closeRequestBody(attemptReq)
			return nil, sr, fmt.Errorf("failed to sign request: %w", err)
		}

		// Set up time measures and execute the request
		if poolName != "" {
			conn.addInFlight(poolName)
		}
		// Do not call UTC() here: it strips the monotonic reading, and
		// time.Since then uses the wall clock. On Windows that clock is
		// coarse enough that a fast localhost RoundTrip reports 0.
		start := time.Now()

		// Apply per-attempt timeout if configured. This creates a child context
		// with a deadline so that each individual RoundTrip is bounded, preventing
		// indefinite hangs on stalled TCP connections. Derived after signing so
		// the timeout budget covers the round-trip, not request preparation.
		var attemptCancel context.CancelFunc
		attemptCtx := req.Context()
		if tr.requestTimeout > 0 {
			attemptCtx, attemptCancel = context.WithTimeout(attemptCtx, tr.requestTimeout)
		}
		// Let an observer open a per-attempt span. Base returns ctx unchanged, so
		// a non-tracing observer adds no context derivation here.
		if obs := observerFromAtomic(&tr.observer); obs != nil {
			attemptCtx = obs.OnAttemptStart(attemptCtx, i)
		}
		// A previous timeout on this node asked for its pooled connection to be
		// drained. Request.Close is how that is spelled: net/http's HTTP/2
		// transport sets doNotReuse on the connection this request is assigned,
		// which stops it being offered to new requests, lets the streams already
		// on it finish, and closes it when the last one does. See
		// [Connection.drainingConn].
		//
		// Picked up here, immediately before the round trip, because the pickup
		// consumes the mark: taken any earlier, a request-preparation failure
		// would return with the mark spent and the stale connection never
		// retired.
		if caught := conn.drainingConn.Swap(0); caught > 0 {
			Debug().Str("conn", conn.URLString).Int64("timedOut", caught).
				Msg("Draining this node's pooled connection")
			attemptReq.Close = true
		}

		res, callerCanceled, err = tr.roundTripAttempt(attemptReq, attemptCtx, req.Context(), conn, mode)
		// Counted before logRoundTrip, which may replace a response body.
		sr.bodyBytes = bufferedLen(res)

		if obs := observerFromAtomic(&tr.observer); obs != nil {
			statusCode := 0
			if res != nil {
				statusCode = res.StatusCode
			}
			obs.OnAttemptEnd(attemptCtx, i, statusCode, err)
		}

		if attemptCancel != nil {
			// A body the attempt has already read whole needs nothing more from
			// the attempt's context, which is cancelled at once. Otherwise the
			// caller reads and closes the body: the timeout bounds only the
			// headers-received phase, because http.Transport will not abort an
			// in-progress body read on a completed RoundTrip when the context
			// expires, and the context is cancelled when the caller closes the
			// body.
			if err != nil || res == nil || bodyDone(res) {
				attemptCancel()
			} else {
				// Wrap the response body so the attempt context is cancelled
				// when the caller closes the body.
				res.Body = &cancelOnCloseBody{ReadCloser: res.Body, cancel: attemptCancel}
			}
		}
		dur := time.Since(start)
		sr.attempt = i
		sr.ttfb = dur
		sr.sendStart = start
		sr.poolName = poolName
		if poolName != "" {
			conn.releaseInFlight(poolName)
		}

		// Log request and response. attemptReq carries the URL actually
		// contacted, so it is what the log should report.
		if tr.logger != nil {
			logReq := attemptReq
			if tr.logger.RequestBodyEnabled() && req.Body != nil && req.Body != http.NoBody && req.GetBody != nil {
				// Refill a copy rather than attemptReq itself: the transport may
				// still be reading attemptReq on the goroutine that writes the
				// request, and this runs after a cancelled RoundTrip has
				// returned.
				logReq = attemptReq.Clone(req.Context())
				//nolint:errcheck // ignored as this is only for logging
				logReq.Body, _ = req.GetBody()
			}
			tr.logRoundTrip(logReq, res, err, start.UTC(), dur)
		}

		if err != nil {
			if tr.metrics != nil {
				tr.metrics.failures.Add(1)
			}

			Debug().Str("conn", conn.URLString).Err(err).Msg("Request failed")

			if callerCanceled {
				break
			}

			// Retry on HTTP/2 stream resets (RST_STREAM frames such as REFUSED_STREAM).
			// Go 1.21+ added As bridging on the vendored internal http2.StreamError
			// (h2_error.go), which matches target structs by field name and type
			// convertibility. The local h2StreamError has the same layout, so
			// errors.AsType succeeds without importing x/net/http2.
			//
			// Note: GOAWAY is handled transparently by Go's HTTP/2 transport, which
			// retries affected requests on a new connection. Stream resets (caught here)
			// are a separate signal indicating the server rejected individual streams.
			if streamErr, ok := errors.AsType[h2StreamError](err); ok {
				Debug().
					Str("conn", conn.URLString).
					Uint32("stream_id", streamErr.StreamID).
					Uint32("code", streamErr.Code).
					Msg("HTTP/2 stream error")
				// Mark draining so OnSuccess from concurrent requests won't resurrect
				// this connection. Requires defaultDrainingQuiescingChecks consecutive
				// successful health checks before resurrection. The drain is a
				// connection-health signal and is independent of whether this
				// request is retried.
				conn.drainingQuiescingRemaining.Store(defaultDrainingQuiescingChecks)
				if !tr.disableRetry {
					shouldRetry = true
				}
			}

			// Report the connection as unsuccessful. This is ordered after the
			// h2StreamError check above so that drainingQuiescingRemaining is set
			// before OnFailure schedules resurrection.
			if tr.router != nil {
				if poolErr := tr.reportRoutedFailure(conn); poolErr != nil { //nolint:contextcheck // resurrection uses the pool's long-lived context.
					Debug().Err(poolErr).Msg("Router error marking connection as failed")
				}
			} else {
				tr.mu.Lock()
				if poolErr := tr.mu.connectionPool.OnFailure(conn); poolErr != nil {
					Debug().Err(poolErr).Msg("Connection pool error marking connection as failed")
				}
				tr.mu.Unlock()
			}

			// Mark connection as needing shard placement confirmation.
			// The node stays out of scored routing candidate sets until
			// /_cat/shards refresh confirms current shard-to-node mappings.
			if conn.setNeedsCatUpdate() == nil {
				if obs := observerFromAtomic(&tr.observer); obs != nil {
					obs.OnShardMapInvalidation(ShardMapInvalidationEvent{
						ConnURL: conn.URLString, ConnName: conn.Name,
						Reason: "transport_error", Timestamp: time.Now().UTC(),
					})
				}
			}
			tr.requestCatRefresh()

			// Retry on EOF errors (connection closed by peer). DisableRetry
			// must win here the same way it does for net.Error and retryable
			// HTTP statuses: a POST that already landed can surface as EOF
			// when the connection drops while the response is in flight, and
			// retrying it would duplicate the write.
			if !tr.disableRetry && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				shouldRetry = true
			}

			// Retry on network errors, but not on timeout errors, unless configured
			if netError, ok := errors.AsType[net.Error](err); ok {
				if (!netError.Timeout() || tr.enableRetryOnTimeout) && !tr.disableRetry {
					shouldRetry = true
				}
			}

			// A body-read failure, or an EOF from RoundTrip because the connection
			// dropped before the response headers, means the node may already have
			// applied the request, so only an operation that is safe to repeat is
			// replayed. The node was still reported failed above.
			if shouldRetry && !repeatable(req.Method, origPath) &&
				(errors.Is(err, ErrResponseBodyRead) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				shouldRetry = false
			}
		} else {
			// Report the connection as successful
			if tr.router != nil {
				tr.reportRoutedSuccess(conn) //nolint:contextcheck // RTT probe uses the pool's long-lived context.
			} else {
				tr.mu.Lock()
				tr.mu.connectionPool.OnSuccess(conn)
				tr.mu.Unlock()
			}

			// When the server signals it will close the connection (Connection: close header
			// or HTTP/1.0 without keep-alive), proactively verify the node is still healthy.
			// This detects graceful shutdowns before the next request fails on a dead connection.
			// Go's net/http strips the Connection hop-by-hop header and sets res.Close instead.
			if res.Close {
				tr.scheduleProactiveHealthCheck(conn) //nolint:contextcheck // runs in the background on the transport's context.
			}
		}

		if res != nil && tr.metrics != nil {
			tr.metrics.incrementResponse(res.StatusCode)
		}

		// Retry on configured response statuses
		if res != nil && !tr.disableRetry {
			for _, code := range tr.retryOnStatus {
				if res.StatusCode == code {
					shouldRetry = true
					shouldCloseBody = true
				}
			}
			// Retryable HTTP status (typically 502/503/504) suggests the
			// target node is unhealthy -- flag it for shard placement refresh.
			if shouldCloseBody {
				if conn.setNeedsCatUpdate() == nil {
					if obs := observerFromAtomic(&tr.observer); obs != nil {
						obs.OnShardMapInvalidation(ShardMapInvalidationEvent{
							ConnURL: conn.URLString, ConnName: conn.Name,
							Reason: "http_status_retry", Timestamp: time.Now().UTC(),
						})
					}
				}
				tr.requestCatRefresh()
			}
		}

		// HTTP 429 (Too Many Requests): mark the pool overloaded and halve
		// cwnd so subsequent requests route to less-loaded nodes. The
		// overloaded flag is only cleared by the stats poller when
		// delta(rejected) == 0.
		if res != nil && res.StatusCode == http.StatusTooManyRequests && poolName != "" {
			if pc := conn.pools.get(poolName); pc != nil {
				if pc.mu.TryLock() {
					if !pc.overloaded.Load() {
						pc.overloaded.Store(true)
						newCwnd := max(pc.cwnd.Load()/2, 1)
						pc.cwnd.Store(newCwnd)
						pc.mu.ssthresh = newCwnd
					}
					pc.mu.Unlock()
				}
			}
			if !tr.disableRetry {
				shouldRetry = true
				shouldCloseBody = true
			}
		}

		// Break if retry should not be performed
		if !shouldRetry {
			break
		}

		if conn != nil {
			if attempts == nil {
				attempts = &routeAttempt{}
			}
			attempts.record(conn)
		}

		// The delay before the next attempt. A retry whose delay would take this
		// request's delays past the retry budget is not made: the response or
		// error just received goes to the caller, its body unread.
		var delay time.Duration
		if tr.retryBackoff != nil && i < tr.maxRetries {
			delay = tr.retryBackoff(i + 1)
			if tr.retryBudget > 0 && retryDelay+delay > tr.retryBudget {
				break
			}
			retryDelay += delay
		}

		// Drain and close body when retrying after response
		if shouldCloseBody && i < tr.maxRetries {
			if res.Body != nil {
				//nolint:errcheck // unexpected but okay if it fails
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
			}
		}

		// Delay the retry by the backoff chosen above.
		if delay > 0 {
			var cancelled bool
			timer := time.NewTimer(delay)
			select {
			case <-req.Context().Done():
				timer.Stop()
				err = req.Context().Err()
				cancelled = true
			case <-timer.C:
			}
			if cancelled {
				break
			}
		}
	}

	// Seed URL fallback: absolute last resort when the entire retry loop
	// failed to obtain a connection from any router policy or pool.
	//
	// req still carries the caller path, which performSeedFallback depends on
	// because it prepends through setReqURL as well. The loop does rewrite req in
	// place on its first attempt, but the cascade only reaches here when an
	// attempt could not obtain a connection, which happens before setReqURL runs;
	// a retry restores the caller path before routing for the same reason.
	if err != nil && errors.Is(err, ErrNoConnections) && !tr.seedFallbackDisabled && tr.seedFallbackPool != nil {
		res, err = tr.performSeedFallback(req.Context(), req, bodyOpen, compressed, &sr, mode)
	} else if bodyOpen {
		// Nothing will send the body, so close it as a RoundTripper does for a
		// request it fails.
		closeRequestBody(req)
	}

	// Wrap the error with the request method and a credential-redacted URL so
	// callers debugging a failure don't have to correlate it back to the
	// request by hand. Skipped when err is nil (the common case) since that
	// would otherwise turn a successful response into a non-nil error.
	if err != nil {
		err = fmt.Errorf(streamErrorFormat, req.Method, redactedRequestURL(sr.sentReq), err)
	}

	return res, sr, err
}

const (
	// streamErrorPrefixFormat is the fmt template for the request-context
	// prefix stream() prepends to a wrapped error: `"METHOD" "url": `. Defined
	// once so production and the tests that assert the prefix stay in sync.
	streamErrorPrefixFormat = "%q %q: "
	// streamErrorFormat wraps a stream() error with that prefix, keeping the
	// original cause reachable through errors.Is/errors.As via %w.
	streamErrorFormat = streamErrorPrefixFormat + "%w"
)

// redactedRequestURL renders req.URL for inclusion in error messages, with
// userinfo and the query string stripped.
//
// setReqURL only ever copies Scheme/Host/Path from the connection URL onto
// req.URL, never User, so basic-auth credentials configured on a connection
// (e.g. https://user:pass@host:9200) do not normally reach req.URL. Userinfo
// is still stripped here as a defense in depth, since req.URL is caller
// input: it is whatever *http.Request was passed to Stream/Request, which a
// caller building requests directly against Transport (bypassing
// opensearchapi) could construct with embedded credentials.
//
// The query string is dropped unconditionally because it routinely carries
// secrets that never touch userinfo -- SigV4 presigned requests place the
// signature and credential scope in query parameters (e.g. X-Amz-Signature,
// X-Amz-Credential), and some deployments accept API keys as a query
// parameter. Method, scheme, host, and path are enough to identify which
// request failed without risking a leak into logs or error-tracking systems.
//
// Clearing the query also clears ForceQuery, so the emptied query renders
// without a trailing "?"; the fragment is dropped too, since it never reaches
// the server and only adds noise to the identifier.
func redactedRequestURL(req *http.Request) string {
	if req == nil || req.URL == nil {
		return "<no url>"
	}
	u := *req.URL
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// defaultOperationClassifier lazily builds a single [OperationClassifier] shared
// across all transports. NewOperationClassifier builds a route trie (moderately
// expensive) and is safe for concurrent use, so it is built once on first use
// and reused. Classify is a zero-allocation trie match on the hot path.
//
//nolint:gochecknoglobals // process-wide immutable classifier, built once
var defaultOperationClassifier = sync.OnceValue(NewOperationClassifier)

// bodyMode says who reads a response body: the caller, or each attempt.
type bodyMode uint8

const (
	// bodyStreamed leaves the body unread for the caller, as [Transport.Stream]
	// returns it.
	bodyStreamed bodyMode = iota
	// bodyBuffered has each attempt read the body whole into a [bufbody.Bytes]
	// before the attempt is judged, as [Transport.Request] returns it.
	bodyBuffered
)

// bodyDone reports whether res's body needs nothing more from the attempt that
// fetched it: the attempt read it whole, or there is none. A RoundTripper
// returns a non-nil body with every response, so a nil one is only defended
// against here.
func bodyDone(res *http.Response) bool {
	if res.Body == nil {
		return true
	}
	_, ok := res.Body.(*bufbody.Bytes)
	return ok
}

// bufferedLen returns the length of res's body when a buffered attempt read it,
// and 0 for a nil response or any other body.
func bufferedLen(res *http.Response) int64 {
	if res == nil {
		return 0
	}
	if b, ok := res.Body.(*bufbody.Bytes); ok {
		return int64(b.Len())
	}
	return 0
}

// repeatable reports whether a request may be sent again after the node may
// already have handled it. It is true for a read-only operation of the built-in
// classifier, never [Config.OperationClassifier], which only labels
// observability. A scroll read is excluded: the server has already advanced the
// cursor, so a replay would skip a page. path is the caller's, without any node
// base path.
func repeatable(method, path string) bool {
	op := defaultOperationClassifier().Classify(method, path)
	return op.IsRead() && op.Category() != CatScroll
}

// operationClassifier returns the transport's route-name classifier: the
// caller-supplied [Config.OperationClassifier] when set, otherwise the shared
// process-wide default. Used only to derive the observability RouteName label.
func (tr *Transport) operationClassifier() *OperationClassifier {
	if tr.classifier != nil {
		return tr.classifier
	}
	return defaultOperationClassifier()
}

// hostPrefixOf returns the "scheme://host[:port]" prefix of u (Host includes the
// port when present), or "" for a nil URL. Cached on each [Connection] at
// construction so the observer path does not rebuild it per request.
func hostPrefixOf(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// newRequestEvent builds a RequestEvent snapshot from the outgoing request and
// the captured stream result. Host comes from sr.hostPort (the node contacted,
// cached on the connection); Path/RouteName/Index also come from sr, captured
// before req.URL was rewritten to the backend.
func newRequestEvent(req *http.Request, sr streamResult) RequestEvent {
	return RequestEvent{
		Method:       req.Method,
		Path:         sr.escapedPath,
		RouteName:    sr.routeName,
		Index:        sr.index,
		PoolName:     sr.poolName,
		Host:         sr.hostPort,
		Attempt:      sr.attempt,
		RequestBytes: req.ContentLength,
	}
}

// roundTripAttempt performs one attempt's RoundTrip and, when this client's own
// timeout fired, asks conn to drain its pooled connection. attemptReq is the
// request to send and attemptCtx its context, already carrying any per-attempt
// timeout and observer span. callerCtx is the caller's own context, consulted
// only to tell a caller cancellation apart from a timeout this client generated.
//
// The drain itself is [Connection.drainingConn]: a later request carries
// Request.Close and net/http retires the connection. Nothing is closed here.
//
// With mode bodyBuffered the response body is read whole before returning; a
// failed read returns the partial response together with an error wrapping
// [ErrResponseBodyRead].
//
// The second result reports a caller cancellation observed when RoundTrip
// (or the body read) returned, before observers or cleanup can cancel any context.
func (tr *Transport) roundTripAttempt(
	attemptReq *http.Request,
	attemptCtx, callerCtx context.Context,
	conn *Connection,
	mode bodyMode,
) (*http.Response, bool, error) {
	// Rebuild the request only when a timeout or observer span actually derived
	// a new context, so the default path allocates nothing.
	if attemptCtx != callerCtx {
		attemptReq = attemptReq.WithContext(attemptCtx)
	}

	res, err := tr.transport.RoundTrip(attemptReq)

	// A buffered attempt reads the body here, while attemptCtx is still live, so
	// the per-attempt timeout bounds the read and a failed read is classified
	// below like a RoundTrip error. The partial body stays on res.
	if err == nil && res != nil && res.Body != nil && mode == bodyBuffered {
		body, rerr := tr.readResponseBody(res)
		res.Body.Close()
		res.Body = bufbody.New(body)
		if rerr != nil {
			err = fmt.Errorf("%w: %w", ErrResponseBodyRead, rerr)
		}
	}
	callerCanceled := err != nil && callerCtx.Err() != nil

	// Ask for a drain only for a timeout we generated. context.DeadlineExceeded
	// reports Timeout() == true, so a caller's own expiring deadline arrives
	// here looking like a timeout; it implicates the caller rather than the
	// connection, and it propagates into the attempt context, so a non-nil
	// callerCtx Err means the cancellation came from above and the connection is
	// left alone. If the caller's deadline expires between our timeout firing
	// and this check the connection is spared, which is the safe direction.
	if err != nil && !callerCanceled {
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			caught := conn.drainingConn.Add(1)
			Debug().Str("conn", conn.URLString).Int64("timedOut", caught).
				Msg("Timed out; asking the next request to drain this node's connection")
		}
	}

	return res, callerCanceled, err
}

// performSeedFallback attempts a single request using the seed URL fallback pool.
// Called as the absolute last resort when all router policies and connection pools
// are exhausted. Does not retry -- this is already the final fallback.
//
// On success: marks the seed connection healthy and sets discoveryNeeded to
// expedite full cluster rediscovery.
// On a transport failure not caused by caller cancellation: marks the seed
// connection as failed so the pool's resurrection timer can schedule retries.
//
// bodyOpen says req.Body is still the caller's open, unsent body. The fallback
// then owns closing it: a body replaced from GetBody is closed here, and one
// handed to the transport is closed by it, so no return path leaves it open.
//
// compressed is the request's body under a CompressorTable, or nil; see
// compressedBody.
func (tr *Transport) performSeedFallback(
	ctx context.Context, req *http.Request, bodyOpen bool, compressed *compressedBody, sr *streamResult,
	mode bodyMode,
) (*http.Response, error) {
	handedOver := false
	if bodyOpen {
		defer func() {
			if !handedOver {
				closeRequestBody(req)
			}
		}()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	conn, err := tr.seedFallbackPool.Next()
	if err != nil {
		return nil, fmt.Errorf("cannot get connection: %w (seed fallback also exhausted)", err)
	}

	Debug().Str("conn", conn.URLString).Msg("Seed fallback: attempting request")

	// Its own request, for the same reason as in stream: the caller's value must
	// come back unmodified, which is the documented contract. ctx is
	// req.Context() at the only call site, so the clone carries the same
	// deadline and cancellation.
	attemptReq := req.Clone(ctx)

	tr.setReqURL(conn.URL, attemptReq)
	tr.setReqAuth(conn.URL, attemptReq)
	sr.hostPort = conn.hostPort // seed node contacted, for the observer event
	sr.sentReq = attemptReq     // carries the seed node URL, for the error wrap

	// Reset body for the fallback attempt.
	replacedBody := false
	if attemptReq.Body != nil && attemptReq.Body != http.NoBody && attemptReq.GetBody != nil {
		body, err := attemptReq.GetBody()
		if err != nil {
			return nil, fmt.Errorf("cannot get request body for seed fallback: %w", err)
		}
		attemptReq.Body = body
		replacedBody = true
	}

	// compressed set GetBody, so the body above was already replaced.
	if compressed != nil {
		//nolint:contextcheck // the version probe outlives this request, so it runs on the transport's context
		if err := compressed.apply(attemptReq, conn); err != nil {
			return nil, err
		}
	}

	if err := tr.signRequest(attemptReq); err != nil {
		if replacedBody {
			closeRequestBody(attemptReq)
		}
		return nil, fmt.Errorf("failed to sign seed fallback request: %w", err)
	}

	// Without a replacement the transport sends the caller's own body and closes it.
	handedOver = !replacedBody

	start := time.Now()

	// Apply per-attempt timeout if configured.
	var attemptCancel context.CancelFunc
	attemptCtx := req.Context()
	if tr.requestTimeout > 0 {
		attemptCtx, attemptCancel = context.WithTimeout(attemptCtx, tr.requestTimeout)
	}

	// See the matching block in stream, including why the pickup waits until
	// here: it consumes the mark, so a preparation failure above must not spend
	// it.
	if caught := conn.drainingConn.Swap(0); caught > 0 {
		Debug().Str("conn", conn.URLString).Int64("timedOut", caught).
			Msg("Seed fallback: draining this node's pooled connection")
		attemptReq.Close = true
	}

	//nolint:contextcheck // child of req.Context()
	res, callerCanceled, err := tr.roundTripAttempt(attemptReq, attemptCtx, req.Context(), conn, mode)
	sr.bodyBytes = bufferedLen(res)

	if attemptCancel != nil {
		if err != nil || res == nil || bodyDone(res) {
			attemptCancel()
		} else {
			res.Body = &cancelOnCloseBody{ReadCloser: res.Body, cancel: attemptCancel}
		}
	}
	dur := time.Since(start)
	sr.sendStart = start
	sr.ttfb = dur

	if tr.logger != nil {
		// attemptReq, not req: it carries the seed URL actually contacted, which
		// is what the log should report. Matches the loop in stream.
		tr.logRoundTrip(attemptReq, res, err, start.UTC(), dur)
	}

	if err != nil {
		Debug().Str("conn", conn.URLString).Err(err).Msg("Seed fallback: request failed")
		if !callerCanceled {
			tr.seedFallbackPool.OnFailure(conn) //nolint:errcheck,contextcheck // fire-and-forget; context in req
		}

		if !errors.Is(err, ErrResponseBodyRead) {
			res = nil
		}

		return res, fmt.Errorf("seed fallback request failed: %w", err)
	}

	Debug().Str("conn", conn.URLString).Msg("Seed fallback: request succeeded, triggering rediscovery")
	tr.seedFallbackPool.OnSuccess(conn) //nolint:contextcheck // fire-and-forget; context in req
	tr.discoveryNeeded.Store(true)
	return res, nil
}

// scheduleProactiveHealthCheck fires an asynchronous health check when a server signals
// connection closure (res.Close == true). This provides early detection of server shutdowns
// before the next request fails on a stale connection.
//
// Throttling uses a double-check RWMutex pattern on conn.proactiveCheck to minimize overhead:
//
//  1. TryRLock: fast-path read of lastAt. If the last check was within resurrectTimeoutInitial,
//     bail. If TryRLock fails, a writer (another goroutine scheduling a check) is active -- bail.
//  2. TryLock: slow-path write to update lastAt and launch the health check. If TryLock fails,
//     another goroutine won the race -- bail.
//
// This ensures that a burst of in-flight requests all receiving Connection: close (e.g., during
// a graceful shutdown) produces at most one health check per resurrectTimeoutInitial interval.
func (tr *Transport) scheduleProactiveHealthCheck(conn *Connection) {
	if tr.healthCheck == nil {
		return
	}

	// Fast path: read-lock to check if a recent proactive check already ran.
	// If TryRLock fails, a writer is active (scheduling a check), so no action is needed.
	if !conn.proactiveCheck.mu.TryRLock() {
		return
	}
	if time.Since(conn.proactiveCheck.mu.lastAt) < tr.resurrectTimeoutInitial {
		conn.proactiveCheck.mu.RUnlock()
		return
	}
	conn.proactiveCheck.mu.RUnlock()

	// Slow path: write-lock to update timestamp and launch check.
	// If TryLock fails, another goroutine won the race -- skip.
	if !conn.proactiveCheck.mu.TryLock() {
		return
	}
	// Re-check under write lock: another goroutine may have updated lastAt between
	// the RUnlock above and TryLock.
	if time.Since(conn.proactiveCheck.mu.lastAt) < tr.resurrectTimeoutInitial {
		conn.proactiveCheck.mu.Unlock()
		return
	}
	conn.proactiveCheck.mu.lastAt = time.Now()
	conn.proactiveCheck.mu.Unlock()

	Debug().Str("conn", conn.URLString).Msg("Connection: close detected, scheduling proactive health check")

	go func() {
		resp, err := tr.healthCheck(tr.ctx, conn, conn.URL)
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}

		if err != nil {
			Debug().Str("conn", conn.URLString).Err(err).Msg("Proactive health check failed")

			// Mark connection as failed to trigger resurrection
			if tr.router != nil {
				if poolErr := tr.reportRoutedFailure(conn); poolErr != nil {
					Debug().Str("conn", conn.URLString).Err(poolErr).Msg("Router error during proactive health check failure")
				}
			} else {
				tr.mu.Lock()
				if poolErr := tr.mu.connectionPool.OnFailure(conn); poolErr != nil {
					Debug().Str("conn", conn.URLString).Err(poolErr).Msg("Pool error during proactive health check failure")
				}
				tr.mu.Unlock()
			}
		} else {
			conn.decrementDrainingQuiescing()
		}
	}()
}

// allConnsPoolOf returns the allConns pool if conn is one of its members, nil
// otherwise. A request can finish on a connection that discovery has removed in
// the meantime, and that connection must not be put back into the pool.
func (tr *Transport) allConnsPoolOf(conn *Connection) *multiServerPool {
	tr.mu.RLock()
	pool, ok := tr.mu.connectionPool.(*multiServerPool)
	tr.mu.RUnlock()
	if !ok || pool == nil {
		return nil
	}

	pool.mu.RLock()
	defer pool.mu.RUnlock()
	if _, isMember := pool.mu.members[conn]; !isMember {
		return nil
	}
	return pool
}

// reportRoutedFailure reports a transport-level failure on a connection the
// router chose.
//
// The router only marks the connection dead; its policy pools have no
// resurrection timers. The allConns pool does, so it hears about the failure
// first: it moves the connection to its dead list and schedules the health
// checks that bring it back. The router's own marking is then a no-op.
func (tr *Transport) reportRoutedFailure(conn *Connection) error {
	var poolErr error
	if pool := tr.allConnsPoolOf(conn); pool != nil {
		poolErr = pool.OnFailure(conn)
	}
	return errors.Join(poolErr, tr.router.OnFailure(conn))
}

// reportRoutedSuccess reports a completed round trip on a connection the router
// chose.
//
// When the connection was on the allConns pool's dead list, such as a zombie
// served because every node was down, that pool has to resurrect it, or its
// lists would no longer match the connection's state.
func (tr *Transport) reportRoutedSuccess(conn *Connection) {
	if !conn.deadSinceIsZero() && conn.loadConnState().lifecycle().has(lcDead) {
		if pool := tr.allConnsPoolOf(conn); pool != nil {
			pool.OnSuccess(conn)
		}
	}
	tr.router.OnSuccess(conn)
}

// syncRouterAfterResurrect lets the router's policy pools pick up a connection
// that the allConns pool resurrected. The connection is shared, but each policy
// pool has its own dead list and moves the connection off it only in CheckDead.
//
// Connections that are still dead have their own resurrection loop in progress,
// and CheckDead skips those, so this does not bypass their backoff.
//
// healthCheck is the allConns pool's own check, the one that just found the
// node alive: the configured one on the seed pool, DefaultHealthCheck once
// discovery has replaced the pool, which is also what discovery passes to
// router.CheckDead.
func (tr *Transport) syncRouterAfterResurrect(healthCheck HealthCheckFunc) {
	if tr.ctx.Err() != nil {
		return
	}
	if healthCheck == nil {
		healthCheck = tr.healthCheck
	}
	if err := tr.router.CheckDead(tr.ctx, healthCheck); err != nil {
		Debug().Err(err).Msg("syncRouterAfterResurrect: router.CheckDead")
	}
}

// URLs returns a list of transport URLs.
func (tr *Transport) URLs() []*url.URL {
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	return tr.mu.connectionPool.URLs()
}

// restoreReqPath puts the caller-supplied path back on a retry's copy, which
// carries the previous attempt's node prefix. See the capture in stream() and
// the contract in [Transport.setReqURL].
func restoreReqPath(req *http.Request, path, rawPath string) {
	req.URL.Path = path
	req.URL.RawPath = rawPath
}

// setReqURL rewrites req.URL to target connection u, prepending u's base
// path onto the current Path/RawPath. It does not remember the original, so it
// must be given a request that still carries the caller-supplied path. stream()
// guarantees that by restoring the captured path onto each retry's copy: without
// a pristine path, a prefixed address (https://host/prefix) would become
// /prefix/prefix/_search on the next attempt, and a prefix-less discovered node
// would keep the leftover prefix (setReqURL returns early without assigning Path
// when the connection has no base path). Route() matches on Path, and leftover
// /prefix/_search is not a miss: the mux treats it as /{index}/_search with
// index "prefix", so the retry would be classified against the wrong index.
func (tr *Transport) setReqURL(u *url.URL, req *http.Request) {
	req.URL.Scheme = u.Scheme
	req.URL.Host = u.Host

	// Scan backwards to find the effective base path length, excluding
	// trailing slashes. This avoids the closure allocation that
	// strings.TrimRight incurs via makeCutsetFunc.
	baseLen := len(u.Path)
	for baseLen > 0 && u.Path[baseLen-1] == '/' {
		baseLen--
	}
	if baseLen == 0 {
		return
	}

	// u.Path[:baseLen] is a substring slice (no allocation). The + operator
	// compiles to concatstring2 which pre-sizes the result exactly.
	base := u.Path[:baseLen]
	req.URL.Path = base + req.URL.Path

	// Preserve percent-encoded path segments (e.g. %2F in document IDs)
	// so EscapedPath() honors RawPath instead of re-encoding from Path.
	if req.URL.RawPath != "" {
		req.URL.RawPath = base + req.URL.RawPath
	}
}

// apiKeyAuthScheme is the Authorization header scheme for API key auth:
// "Authorization: ApiKey <key>" (OpenSearch 3.7+).
const apiKeyAuthScheme = "ApiKey"

func (tr *Transport) setReqAuth(u *url.URL, req *http.Request) {
	if _, ok := req.Header["Authorization"]; !ok {
		if u.User != nil {
			password, _ := u.User.Password()
			req.SetBasicAuth(u.User.Username(), password)
			return
		}

		if tr.apiKey != "" {
			req.Header.Set("Authorization", apiKeyAuthScheme+" "+tr.apiKey)
			return
		}

		if tr.username != "" && tr.password != "" {
			req.SetBasicAuth(tr.username, tr.password)
			return
		}
	}
}

// prepareInternalRequest applies the same decoration the stream() path
// uses -- URL rewrite, User-Agent, Config.Header, basic auth, and the
// configured Signer -- to a request that will be dispatched via raw
// RoundTrip rather than stream(). Background health-check, discovery,
// and node-stats pollers must go through this so SigV4 (and Config.Header)
// apply to them the same way they apply to user traffic.
//
// setReqGlobalHeader runs before setReqAuth, matching stream(). Both are
// add-if-absent, so a Config.Header Authorization wins over Transport
// username/password or URL userinfo.
//
// applyModifier, if non-nil, runs after header injection and before
// signing so any headers it adds are included in the signature.
func (tr *Transport) prepareInternalRequest(u *url.URL, req *http.Request, applyModifier func(*http.Request)) error {
	tr.setReqURL(u, req)
	tr.setReqUserAgent(req)
	tr.setReqGlobalHeader(req)
	tr.setReqAuth(u, req)
	if applyModifier != nil {
		applyModifier(req)
	}
	if err := tr.signRequest(req); err != nil {
		return fmt.Errorf("failed to sign request: %w", err)
	}
	return nil
}

func (tr *Transport) signRequest(req *http.Request) error {
	if tr.signer != nil {
		return tr.signer.SignRequest(req)
	}
	return nil
}

func (tr *Transport) setReqUserAgent(req *http.Request) {
	if req.Header == nil {
		req.Header = make(http.Header, 1)
	}
	req.Header.Set("User-Agent", tr.userAgent)
}

func (tr *Transport) setReqGlobalHeader(req *http.Request) {
	if len(tr.header) > 0 {
		if req.Header == nil {
			req.Header = make(http.Header, len(tr.header))
		}
		for k, v := range tr.header {
			if _, ok := req.Header[http.CanonicalHeaderKey(k)]; !ok {
				for _, vv := range v {
					req.Header.Add(k, vv)
				}
			}
		}
	}
}

func (tr *Transport) logRoundTrip(
	req *http.Request,
	res *http.Response,
	err error,
	start time.Time,
	dur time.Duration,
) {
	var dupRes http.Response
	if res != nil {
		dupRes = *res
	}

	if tr.logger.ResponseBodyEnabled() {
		if res != nil && res.Body != nil && res.Body != http.NoBody {
			//nolint:errcheck // ignored as this is only for logging
			b1, b2, _ := duplicateBody(res.Body)
			dupRes.Body = b1
			res.Body = b2
		}
	}

	//nolint:errcheck // ignored as this is only for logging
	tr.logger.LogRoundTrip(req, &dupRes, err, start, dur)
}

// DefaultHealthCheck performs a health check on the given connection URL, choosing the best
// available endpoint. If the connection has been probed and supports cluster health
// (/_cluster/health?local=true), that endpoint is used for richer data. Otherwise, the
// baseline GET / endpoint is used, and an async probe is launched to detect cluster health support.
//
// This method is exported so users can wrap it with custom logging or metrics.
//
//nolint:nonamedreturns // named returns required for deferred metrics tracking
func (tr *Transport) DefaultHealthCheck(ctx context.Context, conn *Connection, u *url.URL) (res *http.Response, err error) {
	// Track health check outcomes (success/failure) at the top-level entry point.
	// Type-specific counters (baseline vs cluster health) are incremented in the
	// respective methods to accurately count fallback paths.
	if tr.metrics != nil {
		defer func() {
			if err != nil {
				tr.metrics.healthChecksFailed.Add(1)
			} else {
				tr.metrics.healthChecksSuccess.Add(1)
			}
		}()
	}

	// Build the request modifier closure (may be nil)
	applyModifier := tr.healthCheckRequestModifier

	// If conn is nil, fall through to baseline (backward compat for callers without a Connection)
	if conn == nil {
		return tr.baselineHealthCheck(ctx, u, applyModifier)
	}

	// If the connection needs hardware info, substitute this health check cycle
	// with a /_nodes/_local/http,os call. This gets the node's core count without
	// an extra request -- we trade one health check cycle for hardware discovery.
	if conn.loadConnState().lifecycle().has(lcNeedsHardware) {
		return tr.hardwareInfoHealthCheck(ctx, conn, u, applyModifier)
	}

	// Fast path: if cluster health is available, use the richer endpoint
	if conn.hasClusterHealth() {
		return tr.clusterHealthCheck(ctx, conn, u, applyModifier)
	}

	// Otherwise, use baseline GET /
	res, err = tr.baselineHealthCheck(ctx, u, applyModifier)
	if err != nil {
		return nil, err
	}

	// After successful baseline, conditionally launch async probe for cluster health.
	// Skip when cluster health probing is disabled via OPENSEARCH_GO_DISCOVERY_CONFIG.
	if !tr.discoveryFeatures.clusterHealthEnabled() {
		return res, nil
	}

	switch {
	case conn.clusterHealthPending():
		// Never probed -- launch async probe
		//nolint:contextcheck // probe outlives this health check; see probeClusterHealthLocal
		go tr.probeClusterHealthLocal(tr.ctx, conn, u, applyModifier)

	case conn.clusterHealthUnavailable() && tr.maxRetryClusterHealth > 0:
		// Previously unavailable (401/403 from cluster:monitor/health permission check) --
		// check if jittered retry interval has elapsed before re-probing.
		conn.mu.RLock()
		checkedAt := conn.mu.clusterHealthCheckedAt
		conn.mu.RUnlock()

		if !checkedAt.IsZero() {
			elapsed := time.Since(checkedAt)
			// Apply jitter (using the client's healthCheckJitter setting) to the retry
			// interval to prevent thundering herd when multiple connections were probed
			// around the same time.
			// #nosec G404 -- jitter for retry timing doesn't require cryptographic randomness
			jitteredInterval := tr.maxRetryClusterHealth + time.Duration(
				(rand.Float64()*2-1)*tr.healthCheckJitter*float64(tr.maxRetryClusterHealth),
			)
			if elapsed > jitteredInterval {
				//nolint:contextcheck // probe outlives this health check; see probeClusterHealthLocal
				go tr.probeClusterHealthLocal(tr.ctx, conn, u, applyModifier)
			}
		}
	}

	return res, nil
}

// healthCheckContext derives the context for one health-check request from
// parent. A stored healthCheckTimeout of 0 means the timeout is disabled
// (Config.HealthCheckTimeout < 0), so parent is returned without a deadline.
func (tr *Transport) healthCheckContext(parent context.Context) (context.Context, context.CancelFunc) {
	if tr.healthCheckTimeout > 0 {
		return context.WithTimeout(parent, tr.healthCheckTimeout)
	}
	return parent, func() {}
}

// baselineHealthCheck performs the standard GET / health check against an OpenSearch node.
// It validates the response contains core fields (name, cluster_name, version.number).
func (tr *Transport) baselineHealthCheck(ctx context.Context, u *url.URL, applyModifier func(*http.Request)) (*http.Response, error) {
	if tr.metrics != nil {
		tr.metrics.healthChecks.Add(1)
	}

	healthCtx, cancel := tr.healthCheckContext(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, "/", nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}

	if err = tr.prepareInternalRequest(u, req, applyModifier); err != nil {
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}

	res, err := tr.transport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}
	if res == nil {
		return nil, fmt.Errorf("%w: nil response", errHealthCheckFailed)
	}

	if res.StatusCode != http.StatusOK {
		if res.Body != nil {
			//nolint:errcheck // best-effort drain before close on a cleanup path
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		return nil, fmt.Errorf("%w: status %d", errHealthCheckFailed, res.StatusCode)
	}

	if res.Body == nil {
		return nil, fmt.Errorf("%w: nil response body", errHealthCheckFailed)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		//nolint:errcheck // best-effort drain before close on a cleanup path
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}
	res.Body.Close()

	var info OpenSearchInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}

	if info.Name == "" || info.ClusterName == "" || info.Version.Number == "" {
		return nil, fmt.Errorf("%w: invalid response structure", errHealthCheckFailed)
	}

	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

// hardwareInfoHealthCheck substitutes one health check cycle with a
// GET /_nodes/_local/http,os,thread_pool call to discover the node's
// core count and thread pool configurations. On success it stores
// allocatedProcessors and per-pool cwnd ceilings, then clears
// lcNeedsHardware. On any failure it falls back to the baseline health
// check so the connection is not penalized for a hardware info failure.
func (tr *Transport) hardwareInfoHealthCheck(
	ctx context.Context, conn *Connection, u *url.URL, applyModifier func(*http.Request),
) (*http.Response, error) {
	if tr.metrics != nil {
		tr.metrics.healthChecks.Add(1)
	}

	healthCtx, cancel := tr.healthCheckContext(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, "/_nodes/_local/http,os,thread_pool", nil)
	if err != nil {
		return tr.baselineHealthCheck(ctx, u, applyModifier)
	}

	if err = tr.prepareInternalRequest(u, req, applyModifier); err != nil {
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}

	res, err := tr.transport.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}
	if res == nil {
		return nil, fmt.Errorf("%w: nil response", errHealthCheckFailed)
	}

	if res.StatusCode != http.StatusOK {
		if res.Body != nil {
			//nolint:errcheck // best-effort drain before close on a cleanup path
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
		// Non-200 (e.g. 403 from security plugin) -- fall back to baseline.
		// Clear the lcNeedsHardware bit so we don't retry every health check cycle.
		conn.mu.Lock()
		conn.casLifecycle(conn.loadConnState(), 0, 0, lcNeedsHardware) //nolint:errcheck // lock held; only errLifecycleNoop possible
		conn.mu.Unlock()
		return tr.baselineHealthCheck(ctx, u, applyModifier)
	}

	if res.Body == nil {
		return nil, fmt.Errorf("%w: nil response body", errHealthCheckFailed)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		//nolint:errcheck // best-effort drain before close on a cleanup path
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return nil, fmt.Errorf("%w: %w", errHealthCheckFailed, err)
	}
	res.Body.Close()

	// Parse the /_nodes/_local/http,os response. Structure:
	//   { "_nodes": {...}, "cluster_name": "...", "nodes": { "<id>": { "os": { "allocated_processors": N }, ... } } }
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		// Parse failure -- clear bit and treat as successful health check
		// (the node responded, just not in expected format).
		conn.mu.Lock()
		conn.casLifecycle(conn.loadConnState(), 0, 0, lcNeedsHardware) //nolint:errcheck // parse failure; only errLifecycleNoop possible
		conn.mu.Unlock()
		res.Body = io.NopCloser(bytes.NewReader(body))
		return res, nil
	}

	var nodes map[string]nodeInfo
	if err := json.Unmarshal(env["nodes"], &nodes); err != nil {
		conn.mu.Lock()
		conn.casLifecycle(conn.loadConnState(), 0, 0, lcNeedsHardware) //nolint:errcheck // parse failure; only errLifecycleNoop possible
		conn.mu.Unlock()
		res.Body = io.NopCloser(bytes.NewReader(body))
		return res, nil
	}

	// /_nodes/_local returns exactly one node entry.
	for _, node := range nodes {
		if node.OS != nil && node.OS.AllocatedProcessors != nil && *node.OS.AllocatedProcessors > 0 {
			conn.storeAllocatedProcessors(*node.OS.AllocatedProcessors)
		}
		if len(node.ThreadPool) > 0 {
			storeThreadPoolSizes(conn, node.ThreadPool)
			if tr.poolInfoCount.Add(1) >= 1 {
				tr.poolInfoReady.Store(true)
			}
		}
		break
	}

	// Clear lcNeedsHardware -- hardware info obtained (or not available).
	conn.mu.Lock()
	conn.casLifecycle(conn.loadConnState(), 0, 0, lcNeedsHardware) //nolint:errcheck // lock held; only errLifecycleNoop possible
	conn.mu.Unlock()

	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

// clusterHealthCheck performs a GET /_cluster/health?local=true health check.
// This endpoint requires the cluster:monitor/health action privilege from the
// OpenSearch Security plugin (see [ClusterHealthLocal] for permission details).
//
// Status code handling follows the OpenSearch server's response contract:
//   - 200: Success. Parses [ClusterHealthLocal] and stores it on the connection.
//   - 401: Authentication failure (missing/invalid credentials). Falls back to GET /,
//     resets cluster health state to pending, and zeroes out stale cluster health data.
//   - 403: Authorization failure (user lacks cluster:monitor/health privilege). Same
//     fallback behavior as 401 -- the permission may have been revoked at runtime.
//
// fetchClusterHealth performs GET /_cluster/health?local=true against the given URL
// and returns the parsed health data, the HTTP status code, and any error.
//
// On success (200), it returns the parsed ClusterHealthLocal and status 200.
// On HTTP errors (401, 403, 5xx, etc.), it returns nil health, the status code, and nil error.
// On transport/network errors, it returns 0 status and the error.
//
// The caller is responsible for interpreting the status code and deciding how to
// handle auth failures, transient errors, and state transitions.
func (tr *Transport) fetchClusterHealth(
	ctx context.Context, u *url.URL, applyModifier func(*http.Request),
) (*ClusterHealthLocal, int, error) {
	if tr.metrics != nil {
		tr.metrics.clusterHealthChecks.Add(1)
	}

	healthCtx, cancel := tr.healthCheckContext(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, "/_cluster/health", nil)
	if err != nil {
		return nil, 0, fmt.Errorf("creating cluster health request: %w", err)
	}

	req.URL.RawQuery = "local=true"

	if err = tr.prepareInternalRequest(u, req, applyModifier); err != nil {
		return nil, 0, err
	}

	res, err := tr.transport.RoundTrip(req)
	if err != nil {
		return nil, 0, err
	}
	if res == nil {
		return nil, 0, fmt.Errorf("nil response from /_cluster/health")
	}
	defer func() {
		if res.Body != nil {
			// Drain on close: Stream returns the raw RoundTrip body unbuffered
			// safety net. Closing a partially-read body (the non-200 early
			// return below, or the io.ReadAll error path) would otherwise
			// defeat keep-alive. On the success path io.ReadAll has already
			// reached EOF, so the drain is a cheap no-op.
			//nolint:errcheck // best-effort drain before close on a cleanup path
			io.Copy(io.Discard, res.Body)
			res.Body.Close()
		}
	}()

	if res.StatusCode != http.StatusOK {
		return nil, res.StatusCode, nil
	}

	if res.Body == nil {
		return nil, res.StatusCode, fmt.Errorf("nil response body from /_cluster/health")
	}

	body, readErr := io.ReadAll(res.Body)
	if readErr != nil {
		return nil, res.StatusCode, fmt.Errorf("reading /_cluster/health body: %w", readErr)
	}

	var health ClusterHealthLocal
	if jsonErr := json.Unmarshal(body, &health); jsonErr != nil {
		return nil, res.StatusCode, fmt.Errorf("parsing /_cluster/health: %w", jsonErr)
	}

	return &health, res.StatusCode, nil
}

// storeClusterHealth updates the connection's cluster health data under lock.
// storeClusterHealth stores the health data and timestamp on the connection.
// CALLER RESPONSIBILITIES: Caller must hold conn.mu.Lock().
func storeClusterHealth(conn *Connection, health *ClusterHealthLocal) {
	conn.mu.clusterHealth = health
	conn.mu.clusterHealthCheckedAt = time.Now()
}

// resetClusterHealth resets a connection's cluster health state to pending and
// zeros out stale cluster health data. Called when the /_cluster/health endpoint
// returns 401/403 (permission revoked at runtime).
func resetClusterHealth(conn *Connection) {
	conn.mu.Lock()
	conn.mu.clusterHealth = nil
	conn.mu.clusterHealthCheckedAt = time.Time{}
	conn.clearLifecycleBit(lcClusterHealthProbed)    //nolint:errcheck // noop is fine
	conn.clearLifecycleBit(lcClusterHealthAvailable) //nolint:errcheck // noop is fine
	conn.mu.Unlock()
}

//   - 408: Request timeout (only with wait_for_* params, which we don't use). Treated
//     as transient; falls back to GET / without changing state.
//   - 429: Thread pool rejection (backpressure). Transient; falls back to GET /.
//   - 5xx: Server error or node not ready. Transient; falls back to GET /.
func (tr *Transport) clusterHealthCheck(
	ctx context.Context,
	conn *Connection,
	u *url.URL,
	applyModifier func(*http.Request),
) (*http.Response, error) {
	health, statusCode, err := tr.fetchClusterHealth(ctx, u, applyModifier)
	if err != nil {
		// Transport/network error -- fall back to baseline without changing state
		return tr.baselineHealthCheck(ctx, u, applyModifier)
	}

	switch {
	case statusCode == http.StatusOK && health != nil:
		conn.mu.Lock()
		storeClusterHealth(conn, health)
		conn.setLifecycleBit(lcClusterHealthProbed | lcClusterHealthAvailable) //nolint:errcheck // noop is fine
		conn.mu.Unlock()

		// Readiness gate: reject nodes that are still recovering (initializing shards).
		// This prevents slamming a node with traffic while it is still absorbing shard data.
		// Cold-start safety: when all ready connections are down, Next() falls through to
		// tryZombieWithLock(), so requests still succeed via zombie connections. The node
		// will be retried on the next health check cycle once shards finish initializing.
		if health.InitializingShards > 0 {
			return nil, fmt.Errorf("%w: node %s has %d initializing shards (not ready)",
				errHealthCheckFailed, u.Host, health.InitializingShards)
		}

		// Return a synthetic response with the health JSON body for callers that inspect it
		body, err := json.Marshal(health)
		if err != nil {
			// Highly unlikely since health is a simple struct we just unmarshaled
			return nil, fmt.Errorf("failed to marshal health response: %w", err)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil

	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		// Permission revoked -- fall back to GET /, zero out stale data, reset to pending
		resetClusterHealth(conn)
		return tr.baselineHealthCheck(ctx, u, applyModifier)

	default:
		// Transient error (5xx, etc.) -- fall back to baseline without changing state
		return tr.baselineHealthCheck(ctx, u, applyModifier)
	}
}

// probeClusterHealthLocal asynchronously probes whether /_cluster/health?local=true is accessible
// on the given connection. This is called via `go` after a successful baseline health check
// and does NOT block the critical path -- the connection is already ready and serving traffic.
//
// The probe outlives the health check that launches it, so callers pass the transport's
// context rather than the health check's: seed startup cancels the health-check context as
// soon as the first seed is ready. Values carried on the health check's context therefore do
// not reach the probe request. HealthCheckTimeout bounds the probe request.
//
// The probe detects whether the node's credentials have the cluster:monitor/health privilege
// required by the OpenSearch Security plugin. The result determines which endpoint subsequent
// health checks use:
//
//   - 200: Probe succeeded. Sets lcClusterHealthProbed|lcClusterHealthAvailable, populates
//     [Connection.mu.clusterHealth], and records the probe timestamp. Subsequent health
//     checks will use /_cluster/health?local=true for richer data.
//   - 401/403: The cluster:monitor/health privilege is not available. Sets lcClusterHealthProbed
//     only (marking unavailable) and records the timestamp. The client continues using GET /
//     and will retry the probe after MaxRetryClusterHealth elapses (default 4h).
//   - Transient errors (5xx, network, timeout): Leaves state at pending and does NOT
//     record a timestamp, so the probe is retried on the very next health check cycle.
func (tr *Transport) probeClusterHealthLocal(ctx context.Context, conn *Connection, u *url.URL, applyModifier func(*http.Request)) {
	health, statusCode, err := tr.fetchClusterHealth(ctx, u, applyModifier)
	if err != nil {
		// Transient error -- leave at pending (0), retry next health check
		return
	}

	switch {
	case statusCode == http.StatusOK && health != nil:
		// Probe succeeded -- store data and mark available (under conn.mu)
		conn.mu.Lock()
		storeClusterHealth(conn, health)
		conn.setLifecycleBit(lcClusterHealthProbed | lcClusterHealthAvailable) //nolint:errcheck // noop is fine
		conn.mu.Unlock()

	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		// Definitively unavailable -- record timestamp for retry timing
		conn.mu.Lock()
		conn.mu.clusterHealthCheckedAt = time.Now()
		conn.setLifecycleBit(lcClusterHealthProbed)      //nolint:errcheck // noop is fine
		conn.clearLifecycleBit(lcClusterHealthAvailable) //nolint:errcheck // noop is fine
		conn.mu.Unlock()

	default:
		// Transient error (5xx, etc.) -- leave at pending (0), do NOT set timestamp
		// This ensures the probe is retried on the next health check
	}
}

// backoffRetry performs retries with exponential backoff and jitter.
// It calls the provided function up to maxRetries times with delays between attempts.
// Returns nil on success, or the last error encountered.
func backoffRetry(baseDelay time.Duration, maxRetries int, jitter float64, fn func() error) error {
	if maxRetries <= 0 {
		return fn() // Single attempt when retries disabled
	}

	var lastErr error
	for attempt := range maxRetries {
		if err := fn(); err == nil {
			return nil // Success
		} else {
			lastErr = err
		}

		// If this is not the last attempt, wait before retrying
		if attempt < maxRetries-1 && baseDelay > 0 {
			// Exponential backoff: base delay * 2^attempt
			// Cap attempt to prevent overflow (2^30 is ~1 billion, more than enough)
			cappedAttempt := min(attempt, 30)
			delay := time.Duration(int64(baseDelay) * (1 << cappedAttempt))

			// Apply jitter to avoid thundering herd
			// #nosec G404 -- jitter for retry backoff doesn't require cryptographic randomness
			if jitter > 0.0 {
				jitterRange := float64(delay) * jitter
				jitterOffset := (rand.Float64()*2 - 1) * jitterRange // -jitter to +jitter
				delay = time.Duration(float64(delay) + jitterOffset)
			}

			time.Sleep(delay)
		}
	}

	return lastErr
}

// healthCheckWithRetries performs health checks with exponential backoff retry logic.
// It attempts up to the configured maxRetries times with jittered delays between attempts.
// Returns true if the connection is healthy, false otherwise.
//
// On success, records the RTT of the final (successful) attempt to the
// connection's rttRing so that connection scoring has data even for connections
// that have never been through the resurrection path.
func (tr *Transport) healthCheckWithRetries(ctx context.Context, conn *Connection, maxRetries int) bool {
	// Use the provided maxRetries parameter, but respect client's timeout/jitter config
	baseDelay := tr.healthCheckTimeout / 2 // Start with half the timeout as base delay
	if baseDelay <= 0 {
		baseDelay = defaultHealthCheckTimeout / 2 // Fallback if timeout is disabled
	}

	var lastRTT time.Duration
	err := backoffRetry(baseDelay, maxRetries, tr.healthCheckJitter, func() error {
		start := time.Now()
		res, err := tr.DefaultHealthCheck(ctx, conn, conn.URL)
		if err != nil {
			return err
		}
		lastRTT = time.Since(start)
		if res != nil && res.Body != nil {
			res.Body.Close()
		}
		return nil
	})

	if err == nil {
		conn.rttRing.add(lastRTT)
		conn.mu.Lock()
		conn.markAsHealthyWithLock()
		conn.mu.Unlock()
		return true
	}

	return false
}

func initUserAgent() string {
	var b strings.Builder

	b.WriteString("opensearch-go")
	b.WriteRune('/')
	b.WriteString(Version)
	b.WriteRune(' ')
	b.WriteRune('(')
	b.WriteString(runtime.GOOS)
	b.WriteRune(' ')
	b.WriteString(runtime.GOARCH)
	b.WriteString("; ")
	b.WriteString("Go ")
	if v := reGoVersion.ReplaceAllString(runtime.Version(), "$1"); v != "" {
		b.WriteString(v)
	} else {
		b.WriteString(runtime.Version())
	}
	b.WriteRune(')')

	return b.String()
}

// newMultiServerPoolFromClientWithLock creates a multiServerPool initialized
// with the client's current settings (timeouts, health check, cap, etc.). The
// pool's mu-protected fields (ready, dead, members, activeCount) are left at
// zero values -- the caller is responsible for populating them.
//
// This is the single source of truth for client → pool settings propagation.
// Used by promoteConnectionPoolWithLock (single→multi promotion) and
// createOrUpdateMultiNodePoolWithLock (first multi-node discovery).
//
// Caller must hold tr.mu.Lock().
func (tr *Transport) newMultiServerPoolFromClientWithLock(name string, m *metrics) *multiServerPool {
	ctx, cancel := context.WithCancel(tr.ctx)
	pool := &multiServerPool{
		name:                         name,
		ctx:                          ctx,
		cancel:                       cancel,
		resurrectTimeoutInitial:      tr.resurrectTimeoutInitial,
		resurrectTimeoutMax:          tr.resurrectTimeoutMax,
		resurrectTimeoutFactorCutoff: tr.resurrectTimeoutFactorCutoff,
		minimumResurrectTimeout:      tr.minimumResurrectTimeout,
		jitterScale:                  tr.jitterScale,
		serverMaxNewConnsPerSec:      tr.serverMaxNewConnsPerSec,
		clientsPerServer:             tr.clientsPerServer,
		metrics:                      m,
		activeListCapConfig:          tr.activeListCapConfig,
		standbyPromotionChecks:       tr.standbyPromotionChecks,
	}
	pool.mu.activeListCap = tr.activeListCap
	pool.mu.healthCheck = tr.healthCheck
	if obs := tr.observer.Load(); obs != nil {
		pool.observer.Store(obs)
	}
	return pool
}

// promoteConnectionPoolWithLock converts a singleServerPool to multiServerPool while preserving
// metrics, timeout settings, and client configuration. MUST be called while holding client write lock.
// Returns existing pool unchanged if already a multiServerPool.
func (tr *Transport) promoteConnectionPoolWithLock(readyConnections, deadConnections []*Connection) *multiServerPool {
	switch currentPool := tr.mu.connectionPool.(type) {
	case *singleServerPool:
		// Promote from single to multi-node pool using client-configured timeouts.
		// allConns is the full connection inventory; routing policies keep query
		// traffic off dedicated cluster managers (see RoundRobinPolicy).
		filteredReady := make([]*Connection, 0, len(readyConnections))
		filteredDead := make([]*Connection, 0, len(deadConnections))
		filteredReady = append(filteredReady, readyConnections...)
		filteredDead = append(filteredDead, deadConnections...)

		// Shuffle connections for load distribution unless disabled
		if !tr.skipConnectionShuffle && len(filteredReady) > 1 {
			//nolint:gosec // G404: load distribution, not security
			rand.Shuffle(len(filteredReady), func(i, j int) {
				filteredReady[i], filteredReady[j] = filteredReady[j], filteredReady[i]
			})
		}

		pool := tr.newMultiServerPoolFromClientWithLock("allConns", currentPool.metrics)
		pool.mu.ready = filteredReady
		pool.mu.dead = filteredDead
		pool.mu.members = make(map[*Connection]struct{}, max(len(filteredReady)+len(filteredDead), defaultMembersCapacity))
		for _, conn := range filteredReady {
			pool.mu.members[conn] = struct{}{}
		}
		for _, conn := range filteredDead {
			pool.mu.members[conn] = struct{}{}
		}

		// All ready connections start as active with proper state.
		for _, conn := range filteredReady {
			conn.mu.Lock()
			conn.casLifecycle(conn.loadConnState(), 0, lcActive, lcUnknown|lcStandby) //nolint:errcheck // lock held; only errLifecycleNoop possible
			conn.mu.Unlock()
		}
		pool.mu.activeCount = len(filteredReady)

		// Enforce the active list cap: moves overflow active connections to standby.
		pool.enforceActiveCapWithLock()

		Debug().
			Int("ready", len(pool.mu.ready)).
			Int("dead", len(pool.mu.dead)).
			Dur("resurrect_timeout_initial", pool.resurrectTimeoutInitial).
			Int("resurrect_timeout_factor_cutoff", pool.resurrectTimeoutFactorCutoff).
			Msg("Promoted singleServerPool to multiServerPool")

		return pool

	case *multiServerPool:
		// Already a multiServerPool - return unchanged
		return currentPool

	default:
		panic(fmt.Sprintf("unsupported connection pool type for promotion: %T", currentPool))
	}
}

// demoteConnectionPoolWithLock converts a multiServerPool to singleServerPool while preserving
// metrics and selecting the best available connection. MUST be called while holding client write lock.
// Returns existing pool unchanged if already a singleServerPool.
func (tr *Transport) demoteConnectionPoolWithLock() *singleServerPool {
	switch currentPool := tr.mu.connectionPool.(type) {
	case *multiServerPool:
		// Cancel the old pool's context to clean up stale background goroutines.
		if currentPool.cancel != nil {
			currentPool.cancel()
		}

		// Demote from multi-node to single-node pool
		metrics := currentPool.metrics

		currentPool.mu.RLock()
		var connection *Connection

		switch {
		case len(currentPool.mu.ready) > 0:
			connection = currentPool.mu.ready[0]
			Debug().Str("conn", connection.URLString).Msg("Demoting multiServerPool to singleServerPool using ready connection")
		case len(currentPool.mu.dead) > 0:
			connection = currentPool.mu.dead[0]
			Debug().Str("conn", connection.URLString).Msg("Demoting multiServerPool to singleServerPool using dead connection")
		default:
			Debug().Msg("Demoting multiServerPool with no connections available")
		}

		currentPool.mu.RUnlock()

		return newSingleServerPool(connection, metrics)

	case *singleServerPool:
		// Already a singleServerPool - return unchanged
		return currentPool

	default:
		panic(fmt.Sprintf("unsupported connection pool type for demotion: %T", currentPool))
	}
}

// NoOpHealthCheck is a no-operation health check that always succeeds.
// This can be used to disable health checking while maintaining the function signature.
// Returns nil, nil to indicate success without creating response objects.
func NoOpHealthCheck(_ context.Context, _ *Connection, _ *url.URL) (*http.Response, error) {
	return nil, nil //nolint:nilnil // Intentional no-op: nil response + nil error signals "healthy, no body".
}

const (
	routingParam          = "routing"
	routingValueSeparator = ","
)

// extractRouting returns the value of ?routing=X from the request's query
// string, or "" if absent. Uses a zero-alloc linear scan to avoid
// url.Query() overhead on the hot path.
//
// The returned value is URL-decoded (percent-encoded sequences are resolved)
// since OpenSearch's Murmur3HashFunction hashes the decoded routing string.
func extractRouting(req *http.Request) string {
	raw := req.URL.RawQuery

	const needle = routingParam + "="
	for i := 0; i <= len(raw)-len(needle); i++ {
		if raw[i:i+len(needle)] == needle && (i == 0 || raw[i-1] == '&' || raw[i-1] == '?') {
			// Found "routing=" at a valid anchor point.
			valStart := i + len(needle)

			// Find end of value (next '&' or end of string).
			valEnd := valStart
			for valEnd < len(raw) && raw[valEnd] != '&' {
				valEnd++
			}

			val := raw[valStart:valEnd]
			if val == "" {
				return ""
			}

			// Fast path: no percent-encoding present.
			if !strings.Contains(val, "%") {
				return val
			}

			// Slow path: URL-decode the value.
			decoded, err := url.QueryUnescape(val)
			if err != nil {
				return val // Return raw value on decode error.
			}
			return decoded
		}
	}
	return ""
}

const maxConcurrentShardRequestsParam = "max_concurrent_shard_requests"

// appendAdaptiveConcurrency appends max_concurrent_shard_requests=N to the
// request's query string, but only if the caller hasn't already set it.
// Uses a zero-alloc linear scan of RawQuery to check for the existing
// parameter, then appends directly to avoid url.Query() overhead.
func appendAdaptiveConcurrency(req *http.Request, value int) {
	raw := req.URL.RawQuery

	// Zero-alloc check: scan RawQuery for "max_concurrent_shard_requests="
	// anchored at start-of-string or after '&'.
	const needle = maxConcurrentShardRequestsParam + "="
	for i := 0; i <= len(raw)-len(needle); i++ {
		if raw[i:i+len(needle)] == needle && (i == 0 || raw[i-1] == '&') {
			return // Caller already set it; respect the override.
		}
	}

	// Append. strconv.Itoa is allocation-free for small integers (0-99
	// via the small string cache, and a single stack allocation otherwise).
	param := maxConcurrentShardRequestsParam + "=" + strconv.Itoa(value)
	if raw == "" {
		req.URL.RawQuery = param
	} else {
		req.URL.RawQuery = raw + "&" + param
	}
}

// splitRoutingValues splits a comma-separated routing value into individual
// keys, skipping empty segments. Writes into buf to avoid allocation on the
// hot path; callers should use acquireRoutingValues/releaseRoutingValues.
func splitRoutingValues(routingValue string, buf *[]string) []string {
	s := (*buf)[:0]
	for {
		i := strings.Index(routingValue, routingValueSeparator)
		if i < 0 {
			if routingValue != "" {
				s = append(s, routingValue)
			}
			break
		}
		if i > 0 {
			s = append(s, routingValue[:i])
		}
		routingValue = routingValue[i+len(routingValueSeparator):]
	}
	*buf = s
	return s
}

//nolint:gochecknoglobals // sync.Pool must be package-level
var routingValuesPool = sync.Pool{
	New: func() any {
		s := make([]string, 0, 8)
		return &s
	},
}

func acquireRoutingValues() *[]string {
	return routingValuesPool.Get().(*[]string) //nolint:forcetypeassert // pool only stores *[]string
}

func releaseRoutingValues(buf *[]string) {
	*buf = (*buf)[:0]
	routingValuesPool.Put(buf)
}

// cancelOnCloseBody wraps a response body so that a context cancel function
// is called when the body is closed. This ensures per-attempt timeout contexts
// are cleaned up after the caller finishes reading the response.
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

// Close closes the underlying body and cancels the per-attempt context.
func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// closeRequestBody closes the body of a request that is returned without being
// sent, as an [http.RoundTripper] does for a request it fails. A body that
// lends memory, such as a bulk client's buffer, is released by its Close.
func closeRequestBody(req *http.Request) {
	if req.Body != nil && req.Body != http.NoBody {
		_ = req.Body.Close()
	}
}
