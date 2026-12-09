// Package stripe defines the UCAN commands that store and remove stripes,
// and the stripe record.
//
// A stripe is a chunk of data stored as n pieces on n storage nodes, so that
// the data survives the loss of some of them. A scheme says how the pieces
// are made: Reed-Solomon codes the data into k data pieces and m parity
// pieces, and copies stores the whole of it c times. Each piece is a blob on
// its node, added without a digest known in advance.
//
// A client stores a stripe with [Add], sends each piece to its node, and
// learns what became of the stripe from the receipt of the [Accept] task the
// add promises. A complete stripe is described by its [Record], and
// identified by the record's link, S.
package stripe

import (
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

const (
	// ReedSolomonKey is the union key of the Reed-Solomon scheme, in a
	// [Scheme] and in a [Record].
	ReedSolomonKey = "/stripe/rs/0"
	// CopiesKey is the union key of the copies scheme, in a [Scheme] and in a
	// [Record].
	CopiesKey = "/stripe/copies/0"
)

// ReedSolomonScheme is the parameters of a stripe coded with systematic
// Reed-Solomon over GF(2^8), in the interleaved layout. The stripe has K + M
// slots, data pieces first.
type ReedSolomonScheme struct {
	// K is the number of data pieces.
	K uint64 `cborgen:"k" dagjsongen:"k"`
	// M is the number of parity pieces.
	M uint64 `cborgen:"m" dagjsongen:"m"`
	// CellSize is the number of bytes dealt to a data piece at a time.
	CellSize uint64 `cborgen:"cellSize" dagjsongen:"cellSize"`
}

// CopiesScheme is the parameters of a stripe stored as whole copies.
type CopiesScheme struct {
	// Copies is the number of copies, one slot for each.
	Copies uint64 `cborgen:"copies" dagjsongen:"copies"`
}

// SchemeUnion is the encoded form of a [Scheme]: a map with one entry, whose
// key names the scheme and its version. Its generated decoder skips keys it
// does not know and accepts any number of entries, so decode with [Scheme],
// which accepts only a map with exactly one entry.
type SchemeUnion struct {
	ReedSolomon *ReedSolomonScheme `cborgen:"/stripe/rs/0,omitempty" dagjsongen:"/stripe/rs/0,omitempty"`
	Copies      *CopiesScheme      `cborgen:"/stripe/copies/0,omitempty" dagjsongen:"/stripe/copies/0,omitempty"`
}

// Scheme is the scheme of a stripe and its parameters, in the arguments of
// `/stripe/add`. Exactly one arm of a scheme to be encoded is set, and
// encoding any other fails.
//
// A scheme decoded from a key this package does not know has no arm set, and
// [Scheme.Key] returns "". The executor fails such an invocation with
// [UnsupportedSchemeErrorName]. Decoding anything other than a map with
// exactly one entry fails.
type Scheme struct {
	SchemeUnion
}

// AddArguments are the arguments to the `/stripe/add` command.
type AddArguments struct {
	// Scheme is the scheme and its parameters.
	Scheme Scheme `cborgen:"scheme" dagjsongen:"scheme"`
	// Size is the length in bytes of the data the stripe stores, after any
	// encryption.
	Size uint64 `cborgen:"size" dagjsongen:"size"`
	// DigestCode is the code of the multihash function every piece's digest
	// is computed with.
	DigestCode uint64 `cborgen:"digestCode" dagjsongen:"digestCode"`
}

// AddOK is the success result of the `/stripe/add` command.
type AddOK struct {
	// Site is a promise of the `/stripe/accept` task result, which holds the
	// stripe's link and a location claim for each piece.
	Site promise.AwaitOK `cborgen:"site" dagjsongen:"site"`
}

// AcceptArguments are the arguments to the `/stripe/accept` command.
type AcceptArguments struct {
	// Space is the space the stripe is stored in.
	Space did.DID `cborgen:"space" dagjsongen:"space"`
	// Accept holds a promise of each slot's `/blob/accept` task result, in
	// slot order. Each of those tasks awaits the slot's `/http/put`, whose
	// allocation names the `/stripe/add` as its cause.
	Accept []promise.AwaitOK `cborgen:"_accept" dagjsongen:"_accept"`
}

// AcceptOK is the success result of the `/stripe/accept` command.
type AcceptOK struct {
	// Stripe is S, the link of the stripe's [Record].
	Stripe cid.Cid `cborgen:"stripe" dagjsongen:"stripe"`
	// Site holds the link of the location claim for each slot's piece, in
	// slot order.
	Site []cid.Cid `cborgen:"site" dagjsongen:"site"`
}

// RemoveArguments are the arguments to the `/stripe/remove` command. The
// space is the invocation subject.
type RemoveArguments struct {
	// Stripe is S, the link of the stripe's [Record].
	Stripe cid.Cid `cborgen:"stripe" dagjsongen:"stripe"`
}

// ReedSolomonStripe is the record of a stripe coded with a
// [ReedSolomonScheme]. The number of parity pieces is the length of Pieces
// less K.
type ReedSolomonStripe struct {
	// Size is the length in bytes of the data the stripe stores, after any
	// encryption.
	Size uint64 `cborgen:"size"`
	// K is the number of data pieces.
	K uint64 `cborgen:"k"`
	// CellSize is the number of bytes dealt to a data piece at a time.
	CellSize uint64 `cborgen:"cellSize"`
	// Pieces is the digest of each piece in slot order, data then parity.
	// Each is a multihash. The element type is plain bytes because cbor-gen
	// cannot generate a list of a named byte type.
	Pieces [][]byte `cborgen:"pieces"`
}

// CopiesStripe is the record of a stripe stored with a [CopiesScheme].
type CopiesStripe struct {
	// Size is the length in bytes of the data the stripe stores, after any
	// encryption.
	Size uint64 `cborgen:"size"`
	// Digest is the digest of the data, which every copy shares.
	Digest multihash.Multihash `cborgen:"digest"`
	// Copies is the number of copies.
	Copies uint64 `cborgen:"copies"`
}

// RecordUnion is the encoded form of a [Record]: a map with one entry, whose
// key names the scheme and its version. Its generated decoder skips keys it
// does not know and accepts any number of entries, so a record in a format
// this package does not know would decode as empty. Decode with [Record],
// which accepts only a map whose one entry is an arm this package knows.
type RecordUnion struct {
	ReedSolomon *ReedSolomonStripe `cborgen:"/stripe/rs/0,omitempty"`
	Copies      *CopiesStripe      `cborgen:"/stripe/copies/0,omitempty"`
}

// Record is the stripe record: everything needed to read a stripe and to
// rebuild a lost piece of it, apart from where the pieces are stored. It
// holds nothing that changes after the stripe is complete.
//
// A record has exactly one arm set. Encoding any other fails, and so does
// decoding anything other than the encoding this package would write for the
// record: a map whose one entry is an arm this package knows, holding each
// of the arm's fields once and nothing else. A record that decodes therefore
// has the link of the bytes it was decoded from.
// The record is encoded as DAG-CBOR, and [Record.Link] is S.
type Record struct {
	RecordUnion
}
