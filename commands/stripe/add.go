//go:build !codegen

package stripe

import (
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/ucan/command"
)

// Add (/stripe/add) stores a chunk of data in a space as a stripe.
//
// Served by the upload service (subject = the space). The service works out
// each slot's piece length from the size and the scheme, chooses a storage
// node for each slot, and allocates each piece on its node without a digest,
// as `/blob/add` does for a blob added by digest code. The receipt's
// container carries, for each slot, the `/blob/allocate` invocation and
// receipt and the `/http/put` invocation, and for the stripe the
// `/stripe/accept` invocation the receipt promises.
//
// The invocation MUST carry a unique nonce. Every `/http/put` task of the
// stripe is signed with one key derived from the `/stripe/add` task link, and
// without a nonce two stripes of the same size and scheme would share it.
//
// The client sends each piece to its slot's address, hashing it as it goes,
// and concludes each `/http/put`. The service then runs the [Accept] task,
// and the stripe is complete when that task succeeds. Its [Record] then
// exists, and the client builds the same record from the digests it
// computed, with [RecordFor].
//
// Besides the error names in this package, the invocation fails with
// blob.UnsupportedDigestCodeErrorName when the digest code is one the service
// does not support.
var Add = binding.Bind[*AddArguments, *AddOK](command.MustParse("/stripe/add"))

const (
	// MissingNonceErrorName is the stable receipt-failure name when a
	// `/stripe/add` invocation has no nonce.
	MissingNonceErrorName = "MissingNonce"

	// InvalidExpirationErrorName is the stable receipt-failure name when a
	// `/stripe/add` invocation has no expiry, or expires more than an hour
	// after the executor receives it. The invocation can be sent again until
	// it expires, and the executor keeps what it needs to answer it for that
	// long.
	InvalidExpirationErrorName = "InvalidExpiration"

	// UnsupportedSchemeErrorName is the stable receipt-failure name when a
	// `/stripe/add` names a scheme the executor does not support.
	UnsupportedSchemeErrorName = "UnsupportedScheme"

	// InvalidSchemeErrorName is the stable receipt-failure name when the
	// parameters of a scheme are out of range: k, m, the cell size or the
	// number of copies is less than 1, or k + m is greater than 256.
	InvalidSchemeErrorName = "InvalidScheme"

	// InvalidSizeErrorName is the stable receipt-failure name when the size
	// is 0, or is too small for a Reed-Solomon scheme to give every data
	// piece a byte.
	InvalidSizeErrorName = "InvalidSize"

	// PieceTooLargeErrorName is the stable receipt-failure name when the
	// largest piece would be larger than the largest blob the storage nodes
	// accept.
	PieceTooLargeErrorName = "PieceTooLarge"

	// NoRoutingPolicyErrorName is the stable receipt-failure name when the
	// space has no routing policy.
	NoRoutingPolicyErrorName = "NoRoutingPolicy"

	// InsufficientFailureDomainsErrorName is the stable receipt-failure name
	// when the space's routing policy has too few failure domains to spread
	// the stripe's pieces across.
	InsufficientFailureDomainsErrorName = "InsufficientFailureDomains"
)
