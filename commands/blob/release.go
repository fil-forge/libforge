//go:build !codegen

package blob

import (
	"github.com/fil-forge/libforge/commands"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ucan/command"
)

type ReleaseOK = commands.Unit

// Release (/blob/release) is the claim-release inverse of `/blob/allocate`:
// it drops one space's reference to a blob on a storage node. The upload
// service invokes it when a space removes a blob with `/blob/remove`, or
// removes a stripe that holds the blob as a piece with `/stripe/remove`.
//
// Served by storage nodes (subject = the provider DID, invoked by the upload
// service under its registration delegation; the space travels in the
// arguments, matching Allocate/Accept). The node drops the space's
// allocation, acceptance and location claim. Bytes are physically deleted
// only when no space claims the digest anymore — and an accepted blob's
// bytes may additionally be retained until its PDP aggregate root is fully
// retired on-chain. Physical deletion is always asynchronous: the removal
// machinery re-verifies zero claims before every destructive step.
//
// The node does not take the upload service's word that the space asked for
// the removal. The release carries Cause, a link to the space's removal task,
// and that invocation MUST ride in the request container with its proofs. The
// node checks that it is a valid invocation with a proof chain rooted at the
// release's Space, and that it is one of:
//
//   - a `/blob/remove` whose subject is the release's Space and whose digest
//     is the release's Digest;
//   - a `/stripe/remove` whose subject is the release's Space. A stripe is
//     removed by the link of its record, which names no digest, so the
//     release's metadata MUST hold the stripe record under
//     [StripeRecordMetadataKey]. The node checks that the link of the record
//     is the stripe the removal names, and that the record lists the
//     release's Digest as one of its pieces.
//
// The node rejects a release whose cause invocation is absent or is neither
// command (UnknownCause), and one whose cause is not authorized by the space
// or fails the checks above (InvalidCause).
//
// Idempotent: releasing an unknown or already-released blob succeeds. The
// receipt carries no payload (Unit).
var Release = binding.Bind[*ReleaseArguments, *ReleaseOK](command.MustParse("/blob/release"))

// StripeRecordMetadataKey is the key in a release invocation's metadata that
// holds the record of the stripe being removed, as the DAG-CBOR bytes whose
// link identifies the stripe. It is set only when Cause is a `/stripe/remove`
// task.
const StripeRecordMetadataKey = "record"

// UnknownCauseErrorName is the stable receipt-failure name when a release's
// Cause is undefined, the linked invocation is not present in the request
// container, or the linked invocation is neither a `/blob/remove` nor a
// `/stripe/remove` task.
const UnknownCauseErrorName = "UnknownCause"

var ErrUnknownCause = errors.New(UnknownCauseErrorName, "unknown cause invocation")

// InvalidCauseErrorName is the stable receipt-failure name when the linked
// invocation fails validation as a UCAN from Space, its subject does not
// equal Space, or it does not cover Digest: a
// `/blob/remove` of another digest, or a `/stripe/remove` whose stripe record
// is missing from the release's metadata, has another link, or does not list
// Digest.
const InvalidCauseErrorName = "InvalidCause"

var ErrInvalidCause = errors.New(InvalidCauseErrorName, "cause invocation does not match release arguments")
