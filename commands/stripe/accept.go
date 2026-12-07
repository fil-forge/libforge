//go:build !codegen

package stripe

import (
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/ucan/command"
)

// Accept (/stripe/accept) completes a stripe a `/stripe/add` allocated.
//
// The upload service issues the invocation to itself when it answers the
// `/stripe/add`, whose receipt promises its result, and runs it once the
// client has concluded the `/http/put` of every slot. No piece is accepted
// on its storage node before then, so a stripe that cannot complete leaves
// nothing accepted. The receipt tells the client what became of the stripe,
// whatever the outcome.
//
// On success every piece is accepted on its node and the stripe's [Record]
// is stored. The result names the stripe and the location claim for each
// piece, and the receipt's container carries the claims.
//
// When the digests the puts report make a stripe the space already holds,
// none of the new pieces is accepted. The task succeeds with that stripe and
// the location claims of the pieces the space holds.
//
// On failure the stripe is not stored, and the allocations that were not
// accepted are dropped.
var Accept = binding.Bind[*AcceptArguments, *AcceptOK](command.MustParse("/stripe/accept"))

const (
	// PutFailedErrorName is the stable receipt-failure name when the client
	// concluded the `/http/put` of a slot with a failure.
	PutFailedErrorName = "PutFailed"

	// DigestMismatchErrorName is the stable receipt-failure name when the
	// copies of a copies stripe were put with different digests.
	DigestMismatchErrorName = "DigestMismatch"

	// PieceNotAcceptedErrorName is the stable receipt-failure name when a
	// storage node refused to accept a piece, as it does when the bytes it
	// received do not hash to the digest the `/http/put` receipt reports.
	PieceNotAcceptedErrorName = "PieceNotAccepted"

	// StripeExpiredErrorName is the stable receipt-failure name when the
	// stripe's allocations expired before the stripe was complete.
	StripeExpiredErrorName = "StripeExpired"
)
