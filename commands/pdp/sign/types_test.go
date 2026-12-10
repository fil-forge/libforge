package sign_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
	cbg "github.com/whyrusleeping/cbor-gen"

	"github.com/fil-forge/libforge/commands/pdp/sign"
)

func createArgs(id *sign.StorageTermsID) *sign.DataSetCreateArguments {
	return &sign.DataSetCreateArguments{
		DataSet: big.NewInt(987654321),
		Payee:   bytes.Repeat([]byte{0xab}, 20),
		Metadata: sign.Metadata{
			Keys:   []string{"withIPFSIndexing", "source"},
			Values: map[string]string{"withIPFSIndexing": "", "source": "forge"},
		},
		StorageTermsID: id,
	}
}

func encode(t *testing.T, args *sign.DataSetCreateArguments) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, args.MarshalCBOR(&b))
	return b.Bytes()
}

// Arguments without a storage terms ID encode exactly as they did before the
// field existed. The expected bytes were produced by the encoder without the
// field.
func TestDataSetCreateArgumentsWithoutTermsIDKeepWireFormat(t *testing.T) {
	const want = "a365706179656554abababababababababababababababababababab6764617461536574c2443ade68b1686d65746164617461a2646b65797382707769746849504653496e646578696e6766736f757263656676616c756573a266736f7572636565666f726765707769746849504653496e646578696e6760"
	got := encode(t, createArgs(nil))
	require.Equal(t, want, hex.EncodeToString(got))

	var out sign.DataSetCreateArguments
	require.NoError(t, out.UnmarshalCBOR(bytes.NewReader(got)))
	require.Nil(t, out.StorageTermsID)
}

// A storage terms ID goes on the wire as a 32-byte CBOR byte string under
// the key "storageTermsId". The expected bytes were produced by the
// hand-written codec that the generated one replaced.
func TestDataSetCreateArgumentsWithTermsIDWireFormat(t *testing.T) {
	const want = "a465706179656554abababababababababababababababababababab6764617461536574c2443ade68b1686d65746164617461a2646b65797382707769746849504653496e646578696e6766736f757263656676616c756573a266736f7572636565666f726765707769746849504653496e646578696e67606e73746f726167655465726d73496458200046f3d493c4c4978709079c8cf2494f691780c47f2e53d922b277d6d3aac587"
	value, err := hex.DecodeString("0046f3d493c4c4978709079c8cf2494f691780c47f2e53d922b277d6d3aac587")
	require.NoError(t, err)
	got := encode(t, createArgs(&sign.StorageTermsID{Value: [32]byte(value)}))
	require.Equal(t, want, hex.EncodeToString(got))
}

func TestDataSetCreateArgumentsTermsIDRoundTrip(t *testing.T) {
	leadingZero, err := hex.DecodeString("0046f3d493c4c4978709079c8cf2494f691780c47f2e53d922b277d6d3aac587")
	require.NoError(t, err)

	cases := map[string][32]byte{
		"all zero":          {},
		"leading zero byte": [32]byte(leadingZero),
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			in := createArgs(&sign.StorageTermsID{Value: value})
			var out sign.DataSetCreateArguments
			require.NoError(t, out.UnmarshalCBOR(bytes.NewReader(encode(t, in))))
			require.NotNil(t, out.StorageTermsID)
			require.Equal(t, value, out.StorageTermsID.Value)
			require.Equal(t, *in, out)
		})
	}
}

func TestDataSetCreateArgumentsRejectsWrongLengthTermsID(t *testing.T) {
	for _, n := range []int{0, 31, 33} {
		// The encoding without an ID, with one more map entry appended.
		b := encode(t, createArgs(nil))
		b[0] = 0xa4
		var buf bytes.Buffer
		buf.Write(b)
		cw := cbg.NewCborWriter(&buf)
		require.NoError(t, cw.WriteMajorTypeHeader(cbg.MajTextString, uint64(len("storageTermsId"))))
		_, err := cw.WriteString("storageTermsId")
		require.NoError(t, err)
		require.NoError(t, cw.WriteMajorTypeHeader(cbg.MajByteString, uint64(n)))
		_, err = cw.Write(make([]byte, n))
		require.NoError(t, err)

		var out sign.DataSetCreateArguments
		require.Error(t, out.UnmarshalCBOR(bytes.NewReader(buf.Bytes())), "length %d", n)
	}
}
