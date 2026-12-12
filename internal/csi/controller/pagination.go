// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// paginationWindow maps a CSI continuation token onto a half-open page
// [start, end) of a List result and computes the next token.
//
// Token binding (issue #313, KSA-10): callers must have FILTERED the
// result list and SORTED it by a stable key - for volumes the
// (namespace, name) pair, for snapshots the name - BEFORE calling this
// function.  The token is then simply the index of the next entry in
// that filtered, sorted list, so re-deriving the window on a later call
// does not depend on how many raw items or matches the previous call
// happened to see.  (The old code handed out a page-local match counter
// and consumed it as an absolute index into the unfiltered items,
// repeating and skipping entries whenever a filter dropped anything.)
//
// Token errors:
//   - An unparseable or negative token never came from this controller:
//     Aborted.
//   - A token past the end of the current list means objects the caller
//     has not seen yet disappeared underneath it: Aborted ("continuation
//     token no longer valid"), which makes the CO restart the listing.
//     Serving that positionally used to compute a negative slice
//     capacity and panic the controller pod (issue #313).
//   - A token exactly at the end yields an empty page with an empty next
//     token: everything from the token to the former end is gone or
//     already delivered, so the listing is complete.
//
// CSI semantics: MaxEntries == 0 means "the server decides" and is
// treated as "everything up to the end" - one window formula, no
// zero-substitution path that can disagree with it.  MaxEntries < 0 is
// rejected as InvalidArgument.  An empty result and the final page
// always carry an empty next token.
//
// Positional tokens cannot eliminate repeats or skips of individual keys
// when objects are added or removed between two calls - the CSI spec
// makes the CO tolerant of exactly that - but the stable sort the token
// is bound to makes the list converge instead of oscillating.
func paginationWindow(noun string, total int, startingToken string, maxEntries int32) (start, end int, nextToken string, err error) {
	if maxEntries < 0 {
		return 0, 0, "", status.Error(codes.InvalidArgument, "MaxEntries cannot be negative")
	}

	start = 0
	if startingToken != "" {
		n, err := strconv.Atoi(startingToken)
		if err != nil || n < 0 {
			return 0, 0, "", status.Error(codes.Aborted, "StartingToken does not match a token returned by an earlier call")
		}
		start = n
	}

	if start > total {
		// Also when the collection emptied since the token was issued:
		// serving this positionally used to reach a negative-capacity
		// make() and panic the controller (issue #313).
		return 0, 0, "", status.Errorf(codes.Aborted, "no %s at StartingToken: continuation token no longer valid", noun)
	}
	if start == total {
		// The page starts just past the (possibly shrunk) end: nothing
		// remains, the listing completes gracefully.
		return total, total, "", nil
	}

	end = total
	if maxEntries > 0 && int(maxEntries) < total-start {
		end = start + int(maxEntries)
	}

	if end < total {
		nextToken = strconv.Itoa(end)
	}
	return start, end, nextToken, nil
}
