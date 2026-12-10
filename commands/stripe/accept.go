//go:build !codegen

package stripe

import (
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/ucan/command"
)

// Accept (/stripe/accept) completes a stripe a `/stripe/add` allocated.
//
// The upload service issues the invocation to itself when it answers the
// `/stripe/add`, whose receipt promises its result. Its arguments name the
// `/blob/accept` task of each slot, which the service fixes at the same time
// and sends to the slot's storage node later. It asks no storage node to
// accept a piece until the client has concluded the `/http/put` of every
// slot, so a stripe whose puts fail, disagree or never all arrive has
// nothing accepted. The receipt tells the client what became of the stripe,
// whatever the outcome, and a failure does not wait for every put: the task
// fails as soon as the stripe cannot complete.
//
// On success every piece is accepted on its node and the stripe's [Record]
// is stored. The result names the stripe and the location claim for each
// piece, and the receipt's container carries the claims.
//
// When the digests the puts report make a stripe the space already holds,
// none of the new pieces is accepted. The task succeeds with that stripe and
// the location claims of the pieces the space holds.
//
// On failure the stripe is not stored, and nothing allocated for it is kept.
// The allocations that were not accepted are dropped. When a node refuses its
// piece, or the stripe expires, after other nodes accepted theirs, the
// service releases those pieces, unless something else in the space still
// refers to the same bytes on that node: a node holds one claim for a space
// on a digest, whatever shares it. Each release names this task as its cause
// and carries this invocation, its receipt and the space's `/stripe/add`, so
// the node can check that the piece was allocated for a stripe the space
// added and that the stripe failed (see blob.Release).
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

	// StripeExistsErrorName is the stable receipt-failure name when the
	// space came to hold the stripe, from another add of the same data,
	// after storage nodes had begun to accept the pieces of this one. The
	// space holds the stripe; the pieces accepted for this add are released.
	StripeExistsErrorName = "StripeExists"
)
