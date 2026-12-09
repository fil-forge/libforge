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
// removes a stripe that holds the blob as a piece with `/stripe/remove`. It
// also invokes it for a piece a node accepted for a stripe that then failed.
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
// The node does not take the upload service's word that the claim is to be
// dropped. The release carries Cause, a link to the task that justifies it,
// and that invocation MUST ride in the request container.
//
// A removal by the space rides with its proofs. The node checks that it is a
// valid invocation with a proof chain rooted at the release's Space, and that
// it is one of:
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
// A stripe that failed was never stored, so the space has no removal to
// issue for it. Its cause is the `/stripe/accept` task that failed. The
// receipt of that task MUST ride in the request container too, and so MUST
// the space's `/stripe/add` invocation with its proofs. The node checks that:
//
//   - the `/stripe/accept` and its receipt are validly signed by the issuer
//     of the release, and the receipt is a failure;
//   - the Space in the task's arguments is the release's Space;
//   - the `/blob/accept` task that made the node's claim on the release's
//     Digest for the Space is one of those the task's arguments name;
//   - the allocation that claim accepted names the `/stripe/add` in the
//     container as its cause, and that invocation has the release's Space as
//     its subject and a proof chain rooted at it.
//
// The last two checks tie the release to the space. The `/stripe/accept` is
// the upload service's own, so its list of accepts shows nothing by itself:
// it could name the accept of any blob. The allocation shows what the space
// asked for, so only a piece allocated for a stripe the space added can be
// released this way. That the stripe failed is the upload service's to say.
//
// Both tasks are issued when the stripe is added, and the stripe may fail
// much later. The node validates the `/stripe/add` as of the moment before
// its expiry, and does not check the expiry of the `/stripe/accept`, whose
// receipt shows that it ran.
//
// The container MAY also hold the failed `/blob/accept` receipt of the node
// that refused its piece, when there is one. The node does not require it.
//
// The node rejects a release whose cause invocation is absent or is none of
// these commands (UnknownCause), and one whose cause fails the checks above
// (InvalidCause).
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
// container, or the linked invocation is not a `/blob/remove`, a
// `/stripe/remove` or a `/stripe/accept` task.
const UnknownCauseErrorName = "UnknownCause"

var ErrUnknownCause = errors.New(UnknownCauseErrorName, "unknown cause invocation")

// InvalidCauseErrorName is the stable receipt-failure name when the linked
// invocation does not justify the release. A removal fails validation as a
// UCAN from Space, has a subject other than Space, or does not cover Digest:
// a `/blob/remove` of another digest, or a `/stripe/remove` whose stripe
// record is missing from the release's metadata, has another link, or does
// not list Digest. A `/stripe/accept` is not from the issuer of the release,
// has no failure receipt in the request container, is for another space,
// does not name the `/blob/accept` task that made the node's claim, or comes
// without the space's `/stripe/add` that the claim was allocated for.
const InvalidCauseErrorName = "InvalidCause"

var ErrInvalidCause = errors.New(InvalidCauseErrorName, "cause invocation does not match release arguments")
