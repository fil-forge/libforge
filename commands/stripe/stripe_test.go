//go:build !codegen

package stripe_test

import (
	"bytes"
	"encoding/hex"
	"math"
	"strings"
	"testing"

	"github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
)

const sha256Code = uint64(multihash.SHA2_256)

func digestOf(t *testing.T, s string) multihash.Multihash {
	t.Helper()
	d, err := multihash.Sum([]byte(s), multihash.SHA2_256, -1)
	require.NoError(t, err)
	return d
}

func linkOf(t *testing.T, s string) cid.Cid {
	t.Helper()
	return cid.NewCidV1(cid.Raw, digestOf(t, s))
}

func TestAddArgumentsRoundTrip(t *testing.T) {
	for name, tc := range map[string]struct {
		scheme stripe.Scheme
		json   string
	}{
		"reed-solomon": {
			scheme: stripe.ReedSolomon(8, 4, 1<<20),
			json:   `{"digestCode":18,"scheme":{"/stripe/rs/0":{"cellSize":1048576,"k":8,"m":4}},"size":42}`,
		},
		"copies": {
			scheme: stripe.Copies(3),
			json:   `{"digestCode":18,"scheme":{"/stripe/copies/0":{"copies":3}},"size":42}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := stripe.AddArguments{Scheme: tc.scheme, Size: 42, DigestCode: sha256Code}

			var buf bytes.Buffer
			require.NoError(t, in.MarshalCBOR(&buf))
			var out stripe.AddArguments
			require.NoError(t, out.UnmarshalCBOR(&buf))
			require.Equal(t, in, out)

			var js bytes.Buffer
			require.NoError(t, in.MarshalDagJSON(&js))
			require.JSONEq(t, tc.json, js.String())
			var outJS stripe.AddArguments
			require.NoError(t, outJS.UnmarshalDagJSON(&js))
			require.Equal(t, in, outJS)
		})
	}
}

func TestSchemeKey(t *testing.T) {
	require.Equal(t, "/stripe/rs/0", stripe.ReedSolomon(8, 4, 1).Key())
	require.Equal(t, "/stripe/copies/0", stripe.Copies(3).Key())
}

// A scheme this package does not know decodes with no arm, so the executor can
// answer with UnsupportedScheme instead of a decoding failure.
func TestSchemeDecodesUnknownKeyAsNoArm(t *testing.T) {
	var out stripe.AddArguments
	js := `{"digestCode":18,"scheme":{"/stripe/lrc/0":{"k":12}},"size":42}`
	require.NoError(t, out.UnmarshalDagJSON(strings.NewReader(js)))
	require.Equal(t, "", out.Scheme.Key())

	// {"/stripe/lrc/0": {}}
	var s stripe.Scheme
	require.NoError(t, s.UnmarshalCBOR(bytes.NewReader(append([]byte{0xa1, 0x6d}, append([]byte("/stripe/lrc/0"), 0xa0)...))))
	require.Equal(t, "", s.Key())
}

func TestSchemeRejectsInvalidUnion(t *testing.T) {
	var buf bytes.Buffer
	require.Error(t, stripe.Scheme{}.MarshalCBOR(&buf))
	require.Error(t, stripe.Scheme{}.MarshalDagJSON(&buf))

	both := stripe.SchemeUnion{
		ReedSolomon: &stripe.ReedSolomonScheme{K: 8, M: 4, CellSize: 1},
		Copies:      &stripe.CopiesScheme{Copies: 3},
	}
	require.Error(t, stripe.Scheme{SchemeUnion: both}.MarshalCBOR(&buf))
	require.Error(t, stripe.Scheme{SchemeUnion: both}.MarshalDagJSON(&buf))

	var cb, js bytes.Buffer
	require.NoError(t, both.MarshalCBOR(&cb))
	require.NoError(t, both.MarshalDagJSON(&js))
	var out stripe.Scheme
	require.Error(t, out.UnmarshalCBOR(&cb))
	require.Error(t, out.UnmarshalDagJSON(&js))
}

func TestAddOKRoundTrip(t *testing.T) {
	in := stripe.AddOK{Site: promise.AwaitOK{Task: linkOf(t, "a")}}

	var buf bytes.Buffer
	require.NoError(t, in.MarshalCBOR(&buf))
	var out stripe.AddOK
	require.NoError(t, out.UnmarshalCBOR(&buf))
	require.Equal(t, in, out)

	var js bytes.Buffer
	require.NoError(t, in.MarshalDagJSON(&js))
	// One promise, not a list of them.
	require.JSONEq(t, `{"site":{"await/ok":{"/":"`+in.Site.Task.String()+`"}}}`, js.String())
	var outJS stripe.AddOK
	require.NoError(t, outJS.UnmarshalDagJSON(&js))
	require.Equal(t, in, outJS)
}

func TestAcceptRoundTrip(t *testing.T) {
	space, err := did.Parse("did:web:space.example.com")
	require.NoError(t, err)
	args := stripe.AcceptArguments{
		Space:  space,
		Accept: []promise.AwaitOK{{Task: linkOf(t, "a")}, {Task: linkOf(t, "b")}},
	}
	var buf bytes.Buffer
	require.NoError(t, args.MarshalCBOR(&buf))
	var argsOut stripe.AcceptArguments
	require.NoError(t, argsOut.UnmarshalCBOR(&buf))
	require.Equal(t, args, argsOut)

	var js bytes.Buffer
	require.NoError(t, args.MarshalDagJSON(&js))
	require.Contains(t, js.String(), `"_accept"`)
	var argsJS stripe.AcceptArguments
	require.NoError(t, argsJS.UnmarshalDagJSON(&js))
	require.Equal(t, args, argsJS)

	ok := stripe.AcceptOK{Stripe: linkOf(t, "s"), Site: []cid.Cid{linkOf(t, "x"), linkOf(t, "y")}}
	buf.Reset()
	require.NoError(t, ok.MarshalCBOR(&buf))
	var okOut stripe.AcceptOK
	require.NoError(t, okOut.UnmarshalCBOR(&buf))
	require.Equal(t, ok, okOut)

	js.Reset()
	require.NoError(t, ok.MarshalDagJSON(&js))
	var okJS stripe.AcceptOK
	require.NoError(t, okJS.UnmarshalDagJSON(&js))
	require.Equal(t, ok, okJS)
}

func TestRemoveArgumentsRoundTrip(t *testing.T) {
	in := stripe.RemoveArguments{Stripe: linkOf(t, "s")}

	var buf bytes.Buffer
	require.NoError(t, in.MarshalCBOR(&buf))
	var out stripe.RemoveArguments
	require.NoError(t, out.UnmarshalCBOR(&buf))
	require.Equal(t, in, out)

	var js bytes.Buffer
	require.NoError(t, in.MarshalDagJSON(&js))
	require.Equal(t, `{"stripe":{"/":"`+in.Stripe.String()+`"}}`, js.String())
	var outJS stripe.RemoveArguments
	require.NoError(t, outJS.UnmarshalDagJSON(&js))
	require.Equal(t, in, outJS)
}

func TestRecordRoundTrip(t *testing.T) {
	rs, err := stripe.RecordFor(stripe.ReedSolomon(2, 1, 4), 10,
		[]multihash.Multihash{digestOf(t, "a"), digestOf(t, "b"), digestOf(t, "p")})
	require.NoError(t, err)
	require.Equal(t, uint64(2), rs.ReedSolomon.K)
	require.Len(t, rs.ReedSolomon.Pieces, 3)

	d := digestOf(t, "a")
	copies, err := stripe.RecordFor(stripe.Copies(3), 10, []multihash.Multihash{d, d, d})
	require.NoError(t, err)
	require.Equal(t, d, copies.Copies.Digest)

	for name, in := range map[string]stripe.Record{"reed-solomon": rs, "copies": copies} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, in.MarshalCBOR(&buf))
			var out stripe.Record
			require.NoError(t, out.UnmarshalCBOR(&buf))
			require.Equal(t, in, out)
		})
	}
}

// The record's bytes decide S, so they are pinned: a single-entry map under
// the scheme's key, with the arm's fields in DAG-CBOR order.
func TestRecordEncodingIsPinned(t *testing.T) {
	a, b := digestOf(t, "a"), digestOf(t, "b")

	rs, err := stripe.RecordFor(stripe.ReedSolomon(1, 1, 4), 3, []multihash.Multihash{a, b})
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, rs.MarshalCBOR(&buf))
	require.Equal(t,
		"a1"+"6c"+hex.EncodeToString([]byte("/stripe/rs/0"))+
			"a4"+
			"61"+hex.EncodeToString([]byte("k"))+"01"+
			"64"+hex.EncodeToString([]byte("size"))+"03"+
			"66"+hex.EncodeToString([]byte("pieces"))+"82"+
			"5822"+hex.EncodeToString(a)+"5822"+hex.EncodeToString(b)+
			"68"+hex.EncodeToString([]byte("cellSize"))+"04",
		hex.EncodeToString(buf.Bytes()))

	copies, err := stripe.RecordFor(stripe.Copies(2), 3, []multihash.Multihash{a, a})
	require.NoError(t, err)
	buf.Reset()
	require.NoError(t, copies.MarshalCBOR(&buf))
	require.Equal(t,
		"a1"+"70"+hex.EncodeToString([]byte("/stripe/copies/0"))+
			"a3"+
			"64"+hex.EncodeToString([]byte("size"))+"03"+
			"66"+hex.EncodeToString([]byte("copies"))+"02"+
			"66"+hex.EncodeToString([]byte("digest"))+"5822"+hex.EncodeToString(a),
		hex.EncodeToString(buf.Bytes()))
}

func TestRecordLink(t *testing.T) {
	a, b := digestOf(t, "a"), digestOf(t, "b")
	one, err := stripe.RecordFor(stripe.ReedSolomon(1, 1, 4), 3, []multihash.Multihash{a, b})
	require.NoError(t, err)
	two, err := stripe.RecordFor(stripe.ReedSolomon(1, 1, 4), 3, []multihash.Multihash{a, b})
	require.NoError(t, err)

	s, err := one.Link()
	require.NoError(t, err)
	s2, err := two.Link()
	require.NoError(t, err)
	require.Equal(t, s, s2)

	// S is the CID of the encoded record: DAG-CBOR with a SHA2-256 multihash.
	var buf bytes.Buffer
	require.NoError(t, one.MarshalCBOR(&buf))
	sum, err := multihash.Sum(buf.Bytes(), multihash.SHA2_256, -1)
	require.NoError(t, err)
	require.Equal(t, cid.NewCidV1(cid.DagCBOR, sum), s)

	// The order of the pieces is part of the record.
	swapped, err := stripe.RecordFor(stripe.ReedSolomon(1, 1, 4), 3, []multihash.Multihash{b, a})
	require.NoError(t, err)
	s3, err := swapped.Link()
	require.NoError(t, err)
	require.NotEqual(t, s, s3)

	_, err = stripe.Record{}.Link()
	require.Error(t, err)
}

// A record under a key this package does not know fails to decode, and so
// does one with more than one arm. Neither can be encoded.
func TestRecordRejectsInvalidUnion(t *testing.T) {
	var buf bytes.Buffer
	require.Error(t, stripe.Record{}.MarshalCBOR(&buf))

	// {"/stripe/rs/1": {}}
	unknown := append([]byte{0xa1, 0x6c}, append([]byte("/stripe/rs/1"), 0xa0)...)
	var out stripe.Record
	require.Error(t, out.UnmarshalCBOR(bytes.NewReader(unknown)))

	// {}
	require.Error(t, out.UnmarshalCBOR(bytes.NewReader([]byte{0xa0})))

	both := stripe.RecordUnion{
		ReedSolomon: &stripe.ReedSolomonStripe{Size: 1, K: 1, CellSize: 1, Pieces: [][]byte{digestOf(t, "a")}},
		Copies:      &stripe.CopiesStripe{Size: 1, Digest: digestOf(t, "a"), Copies: 1},
	}
	require.Error(t, stripe.Record{RecordUnion: both}.MarshalCBOR(&buf))
	buf.Reset()
	require.NoError(t, both.MarshalCBOR(&buf))
	require.Error(t, out.UnmarshalCBOR(&buf))
}

func TestRecordForRejectsMismatchedPieces(t *testing.T) {
	a, b := digestOf(t, "a"), digestOf(t, "b")

	_, err := stripe.RecordFor(stripe.ReedSolomon(2, 1, 4), 10, []multihash.Multihash{a, b})
	require.Error(t, err)

	_, err = stripe.RecordFor(stripe.Copies(3), 10, []multihash.Multihash{a, a})
	require.Error(t, err)
	_, err = stripe.RecordFor(stripe.Copies(2), 10, []multihash.Multihash{a, b})
	require.Error(t, err)
	_, err = stripe.RecordFor(stripe.Copies(0), 10, nil)
	require.Error(t, err)

	_, err = stripe.RecordFor(stripe.Scheme{}, 10, []multihash.Multihash{a})
	require.Error(t, err)
}

// A union is a map with exactly one entry. A second entry is refused, known
// or not, so nothing is dropped on the way in and a record that decodes
// encodes to the same link.
func TestUnionsRejectOtherEntryCounts(t *testing.T) {
	cborKey := func(k string) []byte { return append([]byte{0x60 + byte(len(k))}, k...) }
	// {"copies": 1}
	copiesScheme := append(cborKey("copies"), 0x01)
	copiesScheme = append([]byte{0xa1}, copiesScheme...)

	var record bytes.Buffer
	valid, err := stripe.RecordFor(stripe.Copies(1), 3, []multihash.Multihash{digestOf(t, "a")})
	require.NoError(t, err)
	require.NoError(t, valid.MarshalCBOR(&record))
	// The bytes after the outer map header: the key and the arm.
	recordEntry := record.Bytes()[1:]

	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	knownScheme := cat(cborKey("/stripe/copies/0"), copiesScheme)

	for name, in := range map[string][]byte{
		"empty":             {0xa0},
		"known and unknown": cat([]byte{0xa2}, knownScheme, cborKey("/stripe/rs/1"), []byte{0xa0}),
		"known and null":    cat([]byte{0xa2}, knownScheme, cborKey("/stripe/rs/0"), []byte{0xf6}),
		"null arm":          cat([]byte{0xa1}, cborKey("/stripe/rs/0"), []byte{0xf6}),
		"not a map":         {0x80},
	} {
		t.Run("scheme cbor "+name, func(t *testing.T) {
			var out stripe.Scheme
			require.Error(t, out.UnmarshalCBOR(bytes.NewReader(in)))
		})
	}

	for name, in := range map[string]string{
		"empty":             `{}`,
		"known and unknown": `{"/stripe/copies/0":{"copies":1},"/stripe/rs/1":{}}`,
		"known and null":    `{"/stripe/copies/0":{"copies":1},"/stripe/rs/0":null}`,
		"two unknown":       `{"/stripe/a/0":{},"/stripe/b/0":{}}`,
		"null arm":          `{"/stripe/rs/0":null}`,
		"not an object":     `[]`,
	} {
		t.Run("scheme json "+name, func(t *testing.T) {
			var out stripe.Scheme
			require.Error(t, out.UnmarshalDagJSON(strings.NewReader(in)))
		})
	}

	for name, in := range map[string][]byte{
		"known and unknown": cat([]byte{0xa2}, recordEntry, cborKey("/stripe/rs/1"), []byte{0xa0}),
		"known and null":    cat([]byte{0xa2}, recordEntry, cborKey("/stripe/rs/0"), []byte{0xf6}),
		"null arm":          cat([]byte{0xa1}, cborKey("/stripe/copies/0"), []byte{0xf6}),
		"not a map":         {0x80},
	} {
		t.Run("record "+name, func(t *testing.T) {
			var out stripe.Record
			require.Error(t, out.UnmarshalCBOR(bytes.NewReader(in)))
		})
	}

	// The same entries, one to a map, decode.
	var s stripe.Scheme
	require.NoError(t, s.UnmarshalCBOR(bytes.NewReader(cat([]byte{0xa1}, knownScheme))))
	require.Equal(t, stripe.Copies(1), s)
	var r stripe.Record
	require.NoError(t, r.UnmarshalCBOR(bytes.NewReader(cat([]byte{0xa1}, recordEntry))))
	require.Equal(t, valid, r)
}

// A record decodes only from the bytes it encodes to, so its link is always
// the CID of the block it was read from.
func TestRecordRejectsNonCanonicalEncoding(t *testing.T) {
	cborKey := func(k string) []byte { return append([]byte{0x60 + byte(len(k))}, k...) }
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	a := digestOf(t, "a")
	digest := cat([]byte{0x58, 0x22}, a)
	rsKey, copiesKey := cborKey("/stripe/rs/0"), cborKey("/stripe/copies/0")

	for name, in := range map[string][]byte{
		"empty rs arm":     cat([]byte{0xa1}, rsKey, []byte{0xa0}),
		"empty copies arm": cat([]byte{0xa1}, copiesKey, []byte{0xa0}),
		"missing field": cat([]byte{0xa1}, copiesKey, []byte{0xa2},
			cborKey("size"), []byte{0x03}, cborKey("copies"), []byte{0x02}),
		"unknown field": cat([]byte{0xa1}, copiesKey, []byte{0xa4},
			cborKey("size"), []byte{0x03}, cborKey("copies"), []byte{0x02},
			cborKey("digest"), digest, cborKey("extra"), []byte{0x01}),
		"repeated field": cat([]byte{0xa1}, copiesKey, []byte{0xa4},
			cborKey("size"), []byte{0x09}, cborKey("size"), []byte{0x03},
			cborKey("copies"), []byte{0x02}, cborKey("digest"), digest),
		"fields out of order": cat([]byte{0xa1}, copiesKey, []byte{0xa3},
			cborKey("copies"), []byte{0x02}, cborKey("size"), []byte{0x03},
			cborKey("digest"), digest),
		"long integer": cat([]byte{0xa1}, copiesKey, []byte{0xa3},
			cborKey("size"), []byte{0x18, 0x03}, cborKey("copies"), []byte{0x02},
			cborKey("digest"), digest),
	} {
		t.Run(name, func(t *testing.T) {
			var out stripe.Record
			require.Error(t, out.UnmarshalCBOR(bytes.NewReader(in)))
		})
	}

	// The canonical form of the same record decodes, and bytes after it are
	// left unread.
	canonical := cat([]byte{0xa1}, copiesKey, []byte{0xa3},
		cborKey("size"), []byte{0x03}, cborKey("copies"), []byte{0x02},
		cborKey("digest"), digest)
	rd := bytes.NewReader(cat(canonical, []byte{0xff}))
	var out stripe.Record
	require.NoError(t, out.UnmarshalCBOR(rd))
	require.Equal(t, 1, rd.Len())
	s, err := out.Link()
	require.NoError(t, err)
	sum, err := multihash.Sum(canonical, multihash.SHA2_256, -1)
	require.NoError(t, err)
	require.Equal(t, cid.NewCidV1(cid.DagCBOR, sum), s)
}

// k + m is compared without adding them, so a sum that wraps cannot pass for
// a small number of pieces.
func TestRecordForRejectsOverflowingScheme(t *testing.T) {
	_, err := stripe.RecordFor(stripe.ReedSolomon(math.MaxUint64, 1, 4), 10, nil)
	require.Error(t, err)
	_, err = stripe.RecordFor(stripe.ReedSolomon(math.MaxUint64, 2, 4), 10, []multihash.Multihash{digestOf(t, "a")})
	require.Error(t, err)
}
