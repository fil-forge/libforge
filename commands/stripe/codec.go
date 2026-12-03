//go:build !codegen

package stripe

import (
	"bytes"
	"io"

	"github.com/fil-forge/ucantone/errors"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

var (
	errNoArm        = errors.New("InvalidUnion", "union holds no known arm")
	errManyArms     = errors.New("InvalidUnion", "union holds more than one arm")
	errPieceCount   = errors.New("InvalidRecord", "number of piece digests does not match the scheme")
	errCopiesDiffer = errors.New("InvalidRecord", "copies do not share one digest")
)

// ReedSolomon returns the scheme of a stripe coded with Reed-Solomon.
func ReedSolomon(k, m, cellSize uint64) Scheme {
	return Scheme{SchemeUnion{ReedSolomon: &ReedSolomonScheme{K: k, M: m, CellSize: cellSize}}}
}

// Copies returns the scheme of a stripe stored as whole copies.
func Copies(copies uint64) Scheme {
	return Scheme{SchemeUnion{Copies: &CopiesScheme{Copies: copies}}}
}

func (s Scheme) arms() int {
	n := 0
	if s.ReedSolomon != nil {
		n++
	}
	if s.Copies != nil {
		n++
	}
	return n
}

// Key returns the union key of the scheme's arm, or "" when the scheme was
// decoded from a key this package does not know.
func (s Scheme) Key() string {
	switch {
	case s.ReedSolomon != nil:
		return ReedSolomonKey
	case s.Copies != nil:
		return CopiesKey
	}
	return ""
}

func (s Scheme) checkEncode() error {
	switch s.arms() {
	case 0:
		return errNoArm
	case 1:
		return nil
	}
	return errManyArms
}

func (s Scheme) checkDecode() error {
	if s.arms() > 1 {
		return errManyArms
	}
	return nil
}

func (s Scheme) MarshalCBOR(w io.Writer) error {
	if err := s.checkEncode(); err != nil {
		return err
	}
	return s.SchemeUnion.MarshalCBOR(w)
}

func (s *Scheme) UnmarshalCBOR(r io.Reader) error {
	if err := s.SchemeUnion.UnmarshalCBOR(r); err != nil {
		return err
	}
	return s.checkDecode()
}

func (s Scheme) MarshalDagJSON(w io.Writer) error {
	if err := s.checkEncode(); err != nil {
		return err
	}
	return s.SchemeUnion.MarshalDagJSON(w)
}

func (s *Scheme) UnmarshalDagJSON(r io.Reader) error {
	if err := s.SchemeUnion.UnmarshalDagJSON(r); err != nil {
		return err
	}
	return s.checkDecode()
}

// RecordFor returns the record of a complete stripe of size bytes stored with
// scheme, from the digest of the piece in each slot, in slot order. It fails
// when the number of digests is not the scheme's number of slots, or when the
// copies of a copies stripe do not share one digest.
func RecordFor(scheme Scheme, size uint64, pieces []multihash.Multihash) (Record, error) {
	if err := scheme.checkEncode(); err != nil {
		return Record{}, err
	}
	if rs := scheme.ReedSolomon; rs != nil {
		if uint64(len(pieces)) != rs.K+rs.M {
			return Record{}, errPieceCount
		}
		digests := make([][]byte, len(pieces))
		for i, p := range pieces {
			digests[i] = p
		}
		return Record{RecordUnion{ReedSolomon: &ReedSolomonStripe{
			Size:     size,
			K:        rs.K,
			CellSize: rs.CellSize,
			Pieces:   digests,
		}}}, nil
	}
	c := scheme.Copies
	if len(pieces) == 0 || uint64(len(pieces)) != c.Copies {
		return Record{}, errPieceCount
	}
	for _, p := range pieces[1:] {
		if !bytes.Equal(p, pieces[0]) {
			return Record{}, errCopiesDiffer
		}
	}
	return Record{RecordUnion{Copies: &CopiesStripe{
		Size:   size,
		Digest: pieces[0],
		Copies: c.Copies,
	}}}, nil
}

func (r Record) check() error {
	n := 0
	if r.ReedSolomon != nil {
		n++
	}
	if r.Copies != nil {
		n++
	}
	switch n {
	case 0:
		return errNoArm
	case 1:
		return nil
	}
	return errManyArms
}

func (r Record) MarshalCBOR(w io.Writer) error {
	if err := r.check(); err != nil {
		return err
	}
	return r.RecordUnion.MarshalCBOR(w)
}

func (r *Record) UnmarshalCBOR(rd io.Reader) error {
	if err := r.RecordUnion.UnmarshalCBOR(rd); err != nil {
		return err
	}
	return r.check()
}

// Link returns S, the link that identifies the stripe: the CID of the record
// encoded as DAG-CBOR, with a SHA2-256 multihash. Two parties that hold the
// same record get the same link.
func (r Record) Link() (cid.Cid, error) {
	var buf bytes.Buffer
	if err := r.MarshalCBOR(&buf); err != nil {
		return cid.Undef, err
	}
	digest, err := multihash.Sum(buf.Bytes(), multihash.SHA2_256, -1)
	if err != nil {
		return cid.Undef, err
	}
	return cid.NewCidV1(cid.DagCBOR, digest), nil
}
