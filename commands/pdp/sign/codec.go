package sign

import (
	"fmt"
	"io"

	cbg "github.com/whyrusleeping/cbor-gen"
)

// StorageTermsID has a hand-written codec because cbor-gen does not support
// a pointer to a fixed-size array, and the field must be optional.

const storageTermsIDLen = 32

func (t *StorageTermsID) MarshalCBOR(w io.Writer) error {
	if t == nil {
		_, err := w.Write(cbg.CborNull)
		return err
	}
	cw := cbg.NewCborWriter(w)
	if err := cw.WriteMajorTypeHeader(cbg.MajByteString, storageTermsIDLen); err != nil {
		return err
	}
	_, err := cw.Write(t.Value[:])
	return err
}

func (t *StorageTermsID) UnmarshalCBOR(r io.Reader) error {
	cr := cbg.NewCborReader(r)
	maj, extra, err := cr.ReadHeader()
	if err != nil {
		return err
	}
	if maj != cbg.MajByteString {
		return fmt.Errorf("storage terms ID: expected byte string, got major type %d", maj)
	}
	if extra != storageTermsIDLen {
		return fmt.Errorf("storage terms ID: expected %d bytes, got %d", storageTermsIDLen, extra)
	}
	var v [storageTermsIDLen]byte
	if _, err := io.ReadFull(cr, v[:]); err != nil {
		return err
	}
	t.Value = v
	return nil
}
