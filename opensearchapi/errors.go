// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

package opensearchapi

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/opensearch-project/opensearch-go/v5"
)

// PartialFailureError is implemented by error types that represent partial
// operation success. When a caller receives a PartialFailureError, the
// accompanying response is fully populated -- use errors.As to inspect
// the failure details while still processing the partial results.
//
// Use [IsPartialFailure] to test, [ToleratePartialFailures] to suppress,
// or [RequireSuccessRate] for threshold-based tolerance. For exact counts,
// use errors.As with the concrete type ([PartialBulkError],
// [PartialSearchError], [ShardFailureError], [MultiSearchItemError], or
// [PartialPITDeleteError]).
type PartialFailureError interface {
	error
	IsPartial() bool
}

// ---------------------------------------------------------------------------
// PartialBulkError
// ---------------------------------------------------------------------------

// PartialBulkError indicates that a bulk operation completed with HTTP 200
// but some items failed. The accompanying BulkResp is fully populated.
type PartialBulkError struct {
	FailedItems    []BulkRespItem
	SucceededCount int
}

var _ PartialFailureError = (*PartialBulkError)(nil)

// Error returns the count of failed items and, when one carries the server's
// error, the first such item's status and error.
func (e *PartialBulkError) Error() string {
	total := e.SucceededCount + len(e.FailedItems)
	msg := fmt.Sprintf("bulk operation partially failed: %d/%d items failed", len(e.FailedItems), total)
	for i := range e.FailedItems {
		if item := &e.FailedItems[i]; item.Error != nil && item.Error.Type != "" {
			return fmt.Sprintf("%s; first failure: status %d: %s", msg, item.Status, item.Error)
		}
	}
	return msg
}

// IsPartial implements [PartialFailureError].
func (e *PartialBulkError) IsPartial() bool { return true }

// ---------------------------------------------------------------------------
// PartialSearchError
// ---------------------------------------------------------------------------

// PartialSearchError indicates that a search-family operation returned
// results but some shards failed. The accompanying response is fully
// populated with whatever hits came back from the successful shards.
type PartialSearchError struct {
	FailedShards int
	TotalShards  int
	Failures     []ShardSearchFailure
}

var _ PartialFailureError = (*PartialSearchError)(nil)

// Error returns the count of failed shards and, when the server described one,
// the first failure: where it happened and why.
func (e *PartialSearchError) Error() string {
	msg := fmt.Sprintf("search partially failed: %d/%d shards failed", e.FailedShards, e.TotalShards)
	return msg + firstShardFailure(e.Failures)
}

// IsPartial implements [PartialFailureError].
func (e *PartialSearchError) IsPartial() bool { return true }

// ---------------------------------------------------------------------------
// PartialPITDeleteError
// ---------------------------------------------------------------------------

// PartialPITDeleteError indicates that a PIT delete completed with HTTP 200
// but the server could not delete some of the PITs it named: their pits[]
// entries report "successful": false. The accompanying response is fully
// populated. A PIT that was not deleted stays open until its keep_alive runs
// out.
type PartialPITDeleteError struct {
	Failed         []PITDeleted
	SucceededCount int
}

var _ PartialFailureError = (*PartialPITDeleteError)(nil)

func (e *PartialPITDeleteError) Error() string {
	total := e.SucceededCount + len(e.Failed)
	return fmt.Sprintf("PIT delete partially failed: %d/%d PITs were not deleted", len(e.Failed), total)
}

// IsPartial implements [PartialFailureError].
func (e *PartialPITDeleteError) IsPartial() bool { return true }

// ---------------------------------------------------------------------------
// MultiSearchItemError
// ---------------------------------------------------------------------------

// MultiSearchItemFailure captures one failed sub-response inside an
// MSearch / MSearchTemplate result: the position within the Responses
// slice plus the spec-driven [ErrorRespBase] envelope (Status int
// and Error ErrorCause). The embedded fields are accessed directly:
// `failure.Status`, `failure.Error`.
type MultiSearchItemFailure struct {
	Index int
	ErrorRespBase
}

// MultiSearchItemError indicates that an MSearch / MSearchTemplate
// response carries one or more sub-queries whose union branch decoded
// as [ErrorRespBase] (a fully-failed sub-query within an
// otherwise-successful envelope). The accompanying response is fully
// populated; callers can inspect successful sub-queries directly while
// iterating Items for the failures.
//
// This is distinct from [PartialSearchError]: shard-level failures are
// masked by the SearchShards bit, while the per-sub-response Error
// surface is masked by the MultiSearchItems bit.
type MultiSearchItemError struct {
	Items          []MultiSearchItemFailure
	SucceededCount int
}

var _ PartialFailureError = (*MultiSearchItemError)(nil)

// Error returns the count of failed sub-queries and, when one carries the
// server's error, the first such sub-query's position, status and error.
func (e *MultiSearchItemError) Error() string {
	total := e.SucceededCount + len(e.Items)
	msg := fmt.Sprintf("multi-search partially failed: %d/%d sub-queries failed", len(e.Items), total)
	for i := range e.Items {
		if item := &e.Items[i]; item.Error.Type != "" {
			return fmt.Sprintf("%s; first failure: sub-query %d, status %d: %s", msg, item.Index, item.Status, item.Error)
		}
	}
	return msg
}

// IsPartial implements [PartialFailureError].
func (e *MultiSearchItemError) IsPartial() bool { return true }

// ---------------------------------------------------------------------------
// Per-operation error containers
// ---------------------------------------------------------------------------
//
// Operations declared in the OpenAPI spec's x-error-responses extension
// can carry more than one wrapper-shape failure on a single response
// (e.g. MSearch surfaces both per-sub-response shard failures AND
// per-sub-response Error envelopes). The per-op error type aggregates
// every sub-error that fired into a Go 1.20 multi-error, so callers can
// either:
//
//   - use [errors.As] against a concrete sub-error type
//     (works whether the response had one or many sub-errors), or
//   - use [errors.As] against the per-op type to enumerate every sub-error
//     via [errors.Unwrap]'s []error contract.
//
// The dispatch handler applies a runtime-collapse rule:
//
//	0 sub-errors  -> returns nil
//	1 sub-error   -> returns the sub-error directly (no wrapper allocated)
//	2+ sub-errors -> returns the per-op type wrapping the slice
//
// Callers writing for known sub-error types are unaffected by the
// collapse rule -- errors.As walks Unwrap() in the multi case and
// matches directly in the single case.

// MSearchErrors aggregates partial-failure sub-errors from an MSearch
// response. Sub-error types include [PartialSearchError] (per-sub-
// response shard envelope) and [MultiSearchItemError] (per-sub-response
// Error object).
//
//nolint:errname // plural form is intentional: a single response can carry multiple sub-errors
type MSearchErrors struct {
	errs []error
}

func (e *MSearchErrors) Error() string   { return formatPerOpErrors("msearch", e.errs) }
func (e *MSearchErrors) Unwrap() []error { return e.errs }

// IsPartial implements [PartialFailureError].
func (e *MSearchErrors) IsPartial() bool { return true }

var _ PartialFailureError = (*MSearchErrors)(nil)

// MSearchTemplateErrors aggregates partial-failure sub-errors from an
// MSearchTemplate response. Same shape as [MSearchErrors] (see that
// type's documentation for the collapse rule and caller patterns).
//
//nolint:errname // plural form is intentional; see MSearchErrors
type MSearchTemplateErrors struct {
	errs []error
}

func (e *MSearchTemplateErrors) Error() string   { return formatPerOpErrors("msearch_template", e.errs) }
func (e *MSearchTemplateErrors) Unwrap() []error { return e.errs }

// IsPartial implements [PartialFailureError].
func (e *MSearchTemplateErrors) IsPartial() bool { return true }

var _ PartialFailureError = (*MSearchTemplateErrors)(nil)

// formatPerOpErrors renders a stable, deterministic error string for a
// per-op aggregate. Used by all <Op>Errors types so their Error()
// outputs share a recognizable prefix and a "; "-separated list of
// sub-error messages.
func formatPerOpErrors(op string, errs []error) string {
	parts := make([]string, len(errs))
	for i, e := range errs {
		parts[i] = e.Error()
	}
	return fmt.Sprintf("%s partial failures: %s", op, strings.Join(parts, "; "))
}

// collapsePerOpErrors implements the runtime-collapse rule documented
// on the per-op error types: returns nil for an empty slice, the lone
// sub-error for a single-element slice, or wrap(errs) otherwise. The
// wrap closure constructs the per-op type from the aggregated errors.
func collapsePerOpErrors(errs []error, wrap func([]error) error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	default:
		if wrap != nil {
			return wrap(errs)
		}
		return errors.Join(errs...)
	}
}

// ---------------------------------------------------------------------------
// Declared error types (x-error-types)
// ---------------------------------------------------------------------------

// errorType is a non-2xx error an operation declares in the spec's
// x-error-types extension: a response with status whose root_cause includes
// rootCause. The generated dispatch passes each one to [classifyError].
type errorType struct {
	status    int
	rootCause string
	wrap      errorWrapFunc
}

// errorWrapFunc builds the typed error for a matched [errorType].
type errorWrapFunc func(*opensearch.StructError) error

// classifyError wraps err in the typed error of the first declared error type
// it matches, or returns err unchanged.
func classifyError(err error, types ...errorType) error {
	se, ok := errors.AsType[*opensearch.StructError](err)
	if !ok {
		return err
	}
	for _, t := range types {
		if se.Status != t.status {
			continue
		}
		if slices.ContainsFunc(se.Err.RootCause, func(c opensearch.RootCause) bool { return c.Type == t.rootCause }) {
			return t.wrap(se)
		}
	}
	return err
}

// SearchContextMissingError is returned by searches and scrolls when the
// server no longer has the PIT or scroll the request named, because it expired
// or was deleted. It wraps the server's error. A caller resuming a scan can
// fall back to search_after without the PIT, keeping the position but not the
// snapshot.
type SearchContextMissingError struct {
	Err *opensearch.StructError
}

func (e *SearchContextMissingError) Error() string {
	return "opensearchapi: the PIT or scroll expired or was deleted: " + e.Err.Error()
}

// Unwrap returns the server's error.
func (e *SearchContextMissingError) Unwrap() error { return e.Err }

// wrapSearchContextMissing builds the error for the SearchContextMissing
// error type.
func wrapSearchContextMissing(se *opensearch.StructError) error {
	return &SearchContextMissingError{Err: se}
}

// ---------------------------------------------------------------------------
// ShardFailureError
// ---------------------------------------------------------------------------

// Write operation names used in [ShardFailureError.Operation].
const (
	OperationIndex  = "index"
	OperationCreate = "create"
	OperationUpdate = "update"
	OperationDelete = "delete"
)

// ShardFailureError indicates that a single-document write operation
// succeeded on the primary shard but one or more replica shards failed.
// The accompanying response is fully populated.
type ShardFailureError struct {
	Operation    string // one of OperationIndex, OperationCreate, OperationUpdate, OperationDelete
	FailedShards int
	TotalShards  int
	// Failures are the replica failures the server reported in the response's
	// _shards, each with the index, the shard, the node and the reason.
	Failures []ShardSearchFailure
}

var _ PartialFailureError = (*ShardFailureError)(nil)

// Error returns the count of failed shards and, when the server described one,
// the first failure: where it happened and why.
func (e *ShardFailureError) Error() string {
	msg := fmt.Sprintf("%s had shard failures: %d/%d shards failed", e.Operation, e.FailedShards, e.TotalShards)
	return msg + firstShardFailure(e.Failures)
}

// IsPartial implements [PartialFailureError].
func (e *ShardFailureError) IsPartial() bool { return true }

// UnionBranchError is returned by a generated union's branch accessor when the
// accessor cannot deliver the branch the caller asked for.
//
// It covers two cases, distinguished by Err:
//
// On a union whose branch the wire names (one with a Type() method), it means the
// union holds a DIFFERENT branch, and Err is nil. The accessor also returns the
// zero value of the branch type, which is indistinguishable from a decoded one --
// a zero GetResult reads as a found=false document -- so the error is the only
// signal that the branch was not the one on the wire.
//
// On a request-selected union (no Type(); the branch is chosen by the request and
// echoed only in the enclosing map's key), it means the retained bytes cannot
// decode as the requested branch at all, and Err wraps the decode failure. It
// does NOT fire when a different branch happens to share the requested branch's
// wire shape -- several metric aggregates all serialize as {"value": N} -- since
// nothing in the payload could tell those apart.
//
// Recover it with [errors.As] and compare Union when a call chain touches more
// than one union.
//
// Union, Want, and Got are branch and type names rather than typed enums: the
// alternative is one error type per generated union (122 of them), all
// structurally identical. Compare Got against the union's Type enum via its
// String method when a switch is needed.
type UnionBranchError struct {
	Union string // generated union type name, e.g. "MGetRespItem"
	Want  string // branch the caller asked for, e.g. "GetResult"
	Got   string // branch actually decoded, "unknown" if never decoded, or "incompatible payload" when Err is set
	Err   error  // the underlying decode failure on a request-selected union; nil otherwise
}

func (e *UnionBranchError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: payload is not branch %s: %v", e.Union, e.Want, e.Err)
	}
	return fmt.Sprintf("%s: holds branch %s, not %s", e.Union, e.Got, e.Want)
}

// Unwrap returns the decode failure this error wraps, or nil when the union
// simply held a different branch.
func (e *UnionBranchError) Unwrap() error { return e.Err }

// ---------------------------------------------------------------------------
// Helper functions
// ---------------------------------------------------------------------------

// firstShardFailure returns "; first failure: " and the first of failures that
// carries the server's error, with the index, shard and node it names, or ""
// when none does.
func firstShardFailure(failures []ShardSearchFailure) string {
	for i := range failures {
		f := &failures[i]
		if f.Reason.Type == "" {
			continue
		}
		var b strings.Builder
		b.WriteString("; first failure: ")
		if f.Index != nil {
			b.WriteString("index ")
			b.WriteString(*f.Index)
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "shard %d", f.Shard)
		if f.Node != nil {
			b.WriteString(", node ")
			b.WriteString(*f.Node)
		}
		b.WriteString(": ")
		b.WriteString(f.Reason.String())
		return b.String()
	}
	return ""
}

// IsPartialFailure reports whether err is a partial failure.
func IsPartialFailure(err error) bool {
	_, ok := errors.AsType[PartialFailureError](err)
	return ok
}

// Errors returns the partial-failure sub-errors carried by err,
// flattening any per-op multi-error wrapper (e.g. [MSearchErrors]) into
// a flat slice.
//
// Use this from caller code so a single switch/default block handles
// both the single-sub-error case (collapse rule returned the bare
// sub-error) and the multi-sub-error case (collapse returned a per-op
// wrapper). Adding new wrapper categories later becomes purely
// additive: a new case in the caller's switch picks up the new type;
// the default keeps catching everything else.
//
//	resp, err := c.MSearch(ctx, req)
//	for _, sub := range opensearchapi.Errors(err) {
//	    switch e := sub.(type) {
//	    case *opensearchapi.PartialSearchError:
//	        // shard aggregation
//	    case *opensearchapi.MultiSearchItemError:
//	        // per-sub-response Error envelope
//	    default:
//	        // transport / HTTP / decoding error
//	    }
//	}
//
// A nil err returns nil. A non-partial err (transport, HTTP, decode)
// returns a single-element slice containing err.
func Errors(err error) []error {
	if err == nil {
		return nil
	}
	return partialSubErrors(err)
}

// partialSubErrors returns the partial-failure sub-errors carried by err.
// For a recognized partial-failure wrapper that implements Unwrap() []error
// (e.g. [MSearchErrors]) it returns the unwrapped slice; for any other
// non-nil err it returns err as a single element. Gating on
// [IsPartialFailure] keeps a joined or third-party multi-error that is not
// itself a partial failure from being silently exploded into its
// sub-errors (which would lose its top-level identity).
func partialSubErrors(err error) []error {
	type multiError interface {
		error
		Unwrap() []error
	}
	if IsPartialFailure(err) {
		if multi, ok := errors.AsType[multiError](err); ok {
			return multi.Unwrap()
		}
	}
	return []error{err}
}

// ToleratePartialFailures returns nil for partial failure errors,
// passes through all other errors unchanged.
func ToleratePartialFailures(err error) error {
	if IsPartialFailure(err) {
		return nil
	}
	return err
}

// RequireSuccessRate returns nil if err is a partial failure whose success
// rate is at or above threshold (0.0 to 1.0) in every failure category it
// carries. Non-partial errors pass through unchanged. A nil err returns nil.
//
// A single response can surface more than one partial-failure category at
// once (e.g. an MSearch carrying both shard failures and fully-failed
// sub-queries, wrapped in [MSearchErrors]). Each category is evaluated
// against threshold independently and the first one below threshold is
// returned, so the call succeeds only when every category clears the bar --
// a first-match check would let a healthy shard rate mask a failed-sub-query
// rate (or vice versa).
//
// The success rate is computed from the integer counts on the concrete error
// type: succeeded/total for [PartialBulkError], [MultiSearchItemError], and
// [PartialPITDeleteError], (total-failed)/total for [PartialSearchError] and
// [ShardFailureError].
func RequireSuccessRate(err error, threshold float64) error {
	if err == nil {
		return nil
	}

	// Evaluate every partial-failure sub-error, not just the first match: a
	// multi-category wrapper (e.g. *MSearchErrors) would otherwise have its
	// later categories ignored by a single errors.AsType.
	matched := false
	for _, sub := range partialSubErrors(err) {
		succeeded, total, ok := partialSuccessCounts(sub)
		if !ok {
			continue
		}
		matched = true
		if total == 0 {
			return err // degenerate category: cannot verify a rate, stay conservative
		}
		if rate := float64(succeeded) / float64(total); rate < threshold {
			return fmt.Errorf("%d/%d succeeded (%.1f%%) below threshold %.1f%%: %w",
				succeeded, total, rate*100, threshold*100, err)
		}
	}
	if !matched {
		return err
	}
	return nil
}

// partialSuccessCounts returns the succeeded/total counts for a single
// concrete partial-failure error, or ok=false if err is not one. Call it on
// an individual sub-error (not a multi-category wrapper) so errors.AsType matches
// the concrete type directly rather than the first sub-error of a wrapper.
func partialSuccessCounts(err error) (int, int, bool) {
	if e, ok := errors.AsType[*PartialBulkError](err); ok {
		return e.SucceededCount, e.SucceededCount + len(e.FailedItems), true
	}
	if e, ok := errors.AsType[*PartialSearchError](err); ok {
		return e.TotalShards - e.FailedShards, e.TotalShards, true
	}
	if e, ok := errors.AsType[*ShardFailureError](err); ok {
		return e.TotalShards - e.FailedShards, e.TotalShards, true
	}
	if e, ok := errors.AsType[*MultiSearchItemError](err); ok {
		return e.SucceededCount, e.SucceededCount + len(e.Items), true
	}
	if e, ok := errors.AsType[*PartialPITDeleteError](err); ok {
		return e.SucceededCount, e.SucceededCount + len(e.Failed), true
	}
	return 0, 0, false
}
