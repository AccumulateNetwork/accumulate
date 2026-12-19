// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol_test

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
)

func TestSignatureFamilyEnum(t *testing.T) {
	cases := []struct {
		family SignatureFamily
		value  uint64
		name   string
	}{
		{SignatureFamilyUnknown, 0, "unknown"},
		{SignatureFamilyEd25519, 1, "ed25519"},
		{SignatureFamilySecp256k1, 2, "secp256k1"},
		{SignatureFamilyRsa, 3, "rsa"},
		{SignatureFamilyEcdsaNist, 4, "ecdsa-nist"},
		{SignatureFamilyMLDSA, 5, "mldsa"},
		{SignatureFamilySLHDSA, 6, "slhdsa"},
	}
	for _, c := range cases {
		require.Equal(t, c.value, c.family.GetEnumValue())
		require.Equal(t, c.name, c.family.String())
		f, ok := SignatureFamilyByName(c.name)
		require.True(t, ok, c.name)
		require.Equal(t, c.family, f)

		b, err := json.Marshal(c.family)
		require.NoError(t, err)
		require.Equal(t, `"`+c.name+`"`, string(b))
	}

	// No family after slhdsa (AIP-061). A value without a family decodes, so
	// that a book or a vote that holds one encodes again unchanged, has a
	// name that round-trips through JSON, and is not defined.
	for _, c := range []struct {
		value uint64
		name  string
	}{{7, "family7"}, {127, "family127"}, {1 << 63, "family9223372036854775808"}} {
		var f SignatureFamily
		require.True(t, f.SetEnumValue(c.value))
		require.False(t, f.IsDefined())
		require.Equal(t, c.name, f.String())
		g, ok := SignatureFamilyByName(c.name)
		require.True(t, ok, c.name)
		require.Equal(t, f, g)

		b, err := json.Marshal(f)
		require.NoError(t, err)
		var h SignatureFamily
		require.NoError(t, json.Unmarshal(b, &h))
		require.Equal(t, f, h)
	}
	for _, name := range []string{"family1", "family6", "family0", "family007", "family", "family-1", "familyx"} {
		_, ok := SignatureFamilyByName(name)
		require.False(t, ok, name)
	}
	require.False(t, SignatureFamilyUnknown.IsDefined())
	for _, c := range cases[1:] {
		require.True(t, c.family.IsDefined(), c.name)
	}
}

func TestSignatureFamilyOfType(t *testing.T) {
	expect := map[SignatureType]SignatureFamily{
		SignatureTypeLegacyED25519:   SignatureFamilyEd25519,
		SignatureTypeED25519:         SignatureFamilyEd25519,
		SignatureTypeRCD1:            SignatureFamilyEd25519,
		SignatureTypeBTC:             SignatureFamilySecp256k1,
		SignatureTypeBTCLegacy:       SignatureFamilySecp256k1,
		SignatureTypeETH:             SignatureFamilySecp256k1,
		SignatureTypeTypedData:       SignatureFamilySecp256k1,
		SignatureTypeEthereumData:    SignatureFamilySecp256k1,
		SignatureTypeRsaSha256:       SignatureFamilyRsa,
		SignatureTypeEcdsaSha256:     SignatureFamilyEcdsaNist,
		SignatureTypeMLDSA87:         SignatureFamilyMLDSA,
		SignatureTypeSLHDSAShake256s: SignatureFamilySLHDSA,
	}

	// Every signature type: key signature types have the family of the table,
	// the others have none
	for v := uint64(0); v < 64; v++ {
		var typ SignatureType
		if !typ.SetEnumValue(v) {
			continue
		}
		f, ok := Family(typ)
		want, isKey := expect[typ]
		require.Equal(t, isKey, ok, "%v", typ)
		if isKey {
			require.Equal(t, want, f, "%v", typ)
		} else {
			require.Equal(t, SignatureFamilyUnknown, f, "%v", typ)
		}
	}

	// A signature and a delegated signature wrapping it, one and two deep
	for typ, want := range expect {
		sig, err := NewSignature(typ)
		require.NoError(t, err)
		// EthereumData is not a key signature but has a family (AIP-058
		// section 1, where AIP-054 is adopted)
		var ks Signature = sig
		if typ != SignatureTypeEthereumData {
			_, ok := sig.(KeySignature)
			require.True(t, ok, "%v", typ)
		}

		f, ok := SignatureFamilyOf(ks)
		require.True(t, ok)
		require.Equal(t, want, f, "%v", typ)

		d1 := &DelegatedSignature{Signature: ks, Delegator: url.MustParse("acc://a.acme/book/1")}
		f, ok = SignatureFamilyOf(d1)
		require.True(t, ok)
		require.Equal(t, want, f, "delegated %v", typ)

		d2 := &DelegatedSignature{Signature: d1, Delegator: url.MustParse("acc://b.acme/book/1")}
		f, ok = SignatureFamilyOf(d2)
		require.True(t, ok)
		require.Equal(t, want, f, "delegated twice %v", typ)
	}

	// Signatures that are not key signatures have no family
	for _, sig := range []Signature{
		new(AuthoritySignature),
		new(PartitionSignature),
		new(ReceiptSignature),
		new(InternalSignature),
		&DelegatedSignature{Signature: new(AuthoritySignature)},
	} {
		_, ok := SignatureFamilyOf(sig)
		require.False(t, ok, "%T", sig)
	}
}

func TestSignatureFamilySets(t *testing.T) {
	E, S, M := SignatureFamilyEd25519, SignatureFamilySecp256k1, SignatureFamilyMLDSA

	require.NoError(t, CheckSignatureFamilySet(nil))
	require.NoError(t, CheckSignatureFamilySet([]SignatureFamily{E, S, M}))
	require.ErrorContains(t, CheckSignatureFamilySet([]SignatureFamily{SignatureFamilyUnknown}), "cannot contain unknown")
	require.ErrorContains(t, CheckSignatureFamilySet([]SignatureFamily{E, E}), "duplicate")
	require.ErrorContains(t, CheckSignatureFamilySet([]SignatureFamily{M, E}), "ascending")
	require.ErrorContains(t, CheckSignatureFamilySet([]SignatureFamily{E, 7}), "cannot contain family7")

	require.Equal(t, []SignatureFamily{E, M}, SignatureFamilySetUnion([]SignatureFamily{M}, []SignatureFamily{E, M}))
	require.Nil(t, SignatureFamilySetUnion(nil, []SignatureFamily{}))
	require.Equal(t, []SignatureFamily{M}, SignatureFamilySetIntersect([]SignatureFamily{E, M}, []SignatureFamily{M}))
	require.Nil(t, SignatureFamilySetIntersect([]SignatureFamily{E}, []SignatureFamily{M}))
	require.True(t, SignatureFamilySetIsSubset(nil, []SignatureFamily{E}))
	require.False(t, SignatureFamilySetIsSubset([]SignatureFamily{E, M}, []SignatureFamily{M}))

	book := new(KeyBook)
	require.False(t, book.HasSignaturePolicy())
	require.True(t, book.AcceptsFamilies([]SignatureFamily{E}))
	require.False(t, book.AcceptsFamilies(nil))
	book.RequiredFamilies = []SignatureFamily{E}
	require.True(t, book.HasSignaturePolicy())
	book.AcceptedFamilies = []SignatureFamily{M}
	require.False(t, book.AcceptsFamilies([]SignatureFamily{E, M}))
	require.True(t, book.AcceptsFamilies([]SignatureFamily{M}))

	// A family without a definition is never accepted, even by a book whose
	// accepted set holds it, or by a book without an accepted set
	book.AcceptedFamilies = []SignatureFamily{M, 7}
	require.False(t, book.AcceptsFamilies([]SignatureFamily{7}))
	require.False(t, book.AcceptsFamilies([]SignatureFamily{M, 7}))
	require.False(t, new(KeyBook).AcceptsFamilies([]SignatureFamily{7}))

	// Enabled families by version
	for _, f := range []SignatureFamily{E, S} {
		require.True(t, SignatureFamilyEnabledAt(f, ExecutorVersionV1))
	}
	require.False(t, SignatureFamilyEnabledAt(SignatureFamilyRsa, ExecutorVersionV2Baikonur))
	require.True(t, SignatureFamilyEnabledAt(SignatureFamilyRsa, ExecutorVersionV2Vandenberg))
	require.True(t, SignatureFamilyEnabledAt(SignatureFamilyEcdsaNist, ExecutorVersionV2Vandenberg))
	require.False(t, SignatureFamilyEnabledAt(M, ExecutorVersionV2Kourou))
	require.True(t, SignatureFamilyEnabledAt(M, ExecutorVersionV2Starbase))
	require.False(t, SignatureFamilyEnabledAt(SignatureFamilyUnknown, ExecutorVersionV2Wallops))
	require.False(t, SignatureFamilyEnabledAt(SignatureFamilySLHDSA, ExecutorVersionV2Starbase))
	require.True(t, SignatureFamilyEnabledAt(SignatureFamilySLHDSA, ExecutorVersionV2Wallops))
}

// policyGolden holds the binary encoding, recorded at d1b91dfc5, of values
// whose AIP-058 fields are empty. Set POLICY_GOLDEN=print to
// print the encodings instead of comparing them.
var policyGolden = map[string]string{
	"key book":           "010a02156163633a2f2f616c6963652e61636d652f626f6f6b0419011701156163633a2f2f616c6963652e61636d652f626f6f6b0502",
	"authority sig":      "010d02176163633a2f2f616c6963652e61636d652f626f6f6b2f3103156163633a2f2f616c6963652e61636d652f626f6f6b040105586163633a2f2f3031303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303040616c6963652e61636d652f746f6b656e7306586163633a2f2f3032303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303040616c6963652e61636d652f626f6f6b2f3107156163633a2f2f626f622e61636d652f626f6f6b2f31",
	"authority sig memo": "010d02176163633a2f2f616c6963652e61636d652f626f6f6b2f3103156163633a2f2f616c6963652e61636d652f626f6f6b040105586163633a2f2f3031303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303040616c6963652e61636d652f746f6b656e7306586163633a2f2f3032303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303030303040616c6963652e61636d652f626f6f6b2f3107156163633a2f2f626f622e61636d652f626f6f6b2f3108046d656d6f",
}

func policyGoldenValues() map[string]interface{ MarshalBinary() ([]byte, error) } {
	book := &KeyBook{Url: url.MustParse("acc://alice.acme/book"), BookType: BookTypeNormal, PageCount: 2}
	book.AddAuthority(url.MustParse("acc://alice.acme/book"))
	txid := url.MustParse("acc://alice.acme/tokens").WithTxID([32]byte{1})
	cause := url.MustParse("acc://alice.acme/book/1").WithTxID([32]byte{2})
	sig := &AuthoritySignature{
		Origin:    url.MustParse("acc://alice.acme/book/1"),
		Authority: url.MustParse("acc://alice.acme/book"),
		Vote:      VoteTypeReject,
		TxID:      txid,
		Cause:     cause,
		Delegator: []*url.URL{url.MustParse("acc://bob.acme/book/1")},
	}
	memo := *sig
	memo.Memo = "memo"
	return map[string]interface{ MarshalBinary() ([]byte, error) }{
		"key book":           book,
		"authority sig":      sig,
		"authority sig memo": &memo,
	}
}

func TestSignaturePolicyEncoding(t *testing.T) {
	values := policyGoldenValues()

	t.Run("Zero values encode as recorded", func(t *testing.T) {
		for name, v := range values {
			b, err := v.MarshalBinary()
			require.NoError(t, err)
			if os.Getenv("POLICY_GOLDEN") == "print" {
				t.Logf("%q: %q,", name, hex.EncodeToString(b))
				continue
			}
			require.Equal(t, policyGolden[name], hex.EncodeToString(b), name)
		}
	})

	E, M := SignatureFamilyEd25519, SignatureFamilyMLDSA

	t.Run("KeyBook", func(t *testing.T) {
		for _, sets := range [][2][]SignatureFamily{
			{nil, nil},
			{{M}, nil},
			{nil, {E}},
			{{E, M}, {E, M}},
		} {
			book := *values["key book"].(*KeyBook)
			book.AcceptedFamilies, book.RequiredFamilies = sets[0], sets[1]
			roundTripBinaryAndJSON(t, &book, new(KeyBook))
		}

		// Field numbers 6 and 7, after PageCount (5)
		book := &KeyBook{PageCount: 1, AcceptedFamilies: []SignatureFamily{M}, RequiredFamilies: []SignatureFamily{E}}
		b, err := book.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, "010a"+"040180"+"0501"+"0605"+"0701", hex.EncodeToString(b))

		j, err := json.Marshal(book)
		require.NoError(t, err)
		require.Contains(t, string(j), `"acceptedFamilies":["mldsa"]`)
		require.Contains(t, string(j), `"requiredFamilies":["ed25519"]`)
	})

	t.Run("SetSignaturePolicy", func(t *testing.T) {
		op := &SetSignaturePolicyKeyPageOperation{Accepted: []SignatureFamily{E, M}, Required: []SignatureFamily{M}}
		require.Equal(t, KeyPageOperationTypeSetSignaturePolicy, op.Type())
		require.Equal(t, uint64(9), op.Type().GetEnumValue())
		require.Equal(t, "setSignaturePolicy", op.Type().String())
		roundTripBinaryAndJSON(t, op, new(SetSignaturePolicyKeyPageOperation))

		b, err := op.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, "0109"+"0201"+"0205"+"0305", hex.EncodeToString(b))

		// Within an UpdateKeyPage
		body := &UpdateKeyPage{Operation: []KeyPageOperation{op, &SetThresholdKeyPageOperation{Threshold: 2}}}
		roundTripBinaryAndJSON(t, body, new(UpdateKeyPage))

		// Empty sets remove the policy and encode only the type
		empty := new(SetSignaturePolicyKeyPageOperation)
		b, err = empty.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, "0109", hex.EncodeToString(b))
	})

	t.Run("Non-canonical sets decode", func(t *testing.T) {
		for _, set := range [][]SignatureFamily{
			{M, E},
			{E, E},
			{SignatureFamilyUnknown, E},
			{E, 7},
		} {
			op := &SetSignaturePolicyKeyPageOperation{Accepted: set, Required: set}
			out := roundTripBinaryAndJSON(t, op, new(SetSignaturePolicyKeyPageOperation))
			require.Equal(t, set, out.Accepted)
			require.Error(t, CheckSignatureFamilySet(out.Accepted))
		}
	})

	t.Run("AuthoritySignature", func(t *testing.T) {
		sig := *values["authority sig memo"].(*AuthoritySignature)
		sig.Families = []SignatureFamily{E, M}
		out := roundTripBinaryAndJSON(t, &sig, new(AuthoritySignature))
		require.Equal(t, "memo", out.Memo)
		require.Equal(t, []SignatureFamily{E, M}, out.Families)

		// Memo is field 8, field 9 is reserved (Decision on main) and Families
		// is field 10
		b, err := (&AuthoritySignature{Memo: "m", Families: []SignatureFamily{M}}).MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, "010d"+"08016d"+"0a05", hex.EncodeToString(b))

		// Data in the reserved field 9 stays extra data, and so does the
		// Families value after it
		in, err := hex.DecodeString("010d" + "08016d" + "0901" + "0a05")
		require.NoError(t, err)
		out = new(AuthoritySignature)
		require.NoError(t, out.UnmarshalBinary(in))
		require.Empty(t, out.Families)
		b, err = out.MarshalBinary()
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(in), hex.EncodeToString(b))

		j, err := json.Marshal(&sig)
		require.NoError(t, err)
		require.Contains(t, string(j), `"families":["ed25519","mldsa"]`)

		// The hash changes with the families
		a := *values["authority sig"].(*AuthoritySignature)
		c := a
		c.Families = []SignatureFamily{M}
		require.NotEqual(t, a.Hash(), c.Hash())
	})
}

type binaryJSON interface {
	MarshalBinary() ([]byte, error)
	UnmarshalBinary([]byte) error
}

func roundTripBinaryAndJSON[T binaryJSON](t *testing.T, v T, out T) T {
	t.Helper()
	b, err := v.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, out.UnmarshalBinary(b))
	b2, err := out.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, b, b2)

	j, err := json.Marshal(v)
	require.NoError(t, err)
	j2, err := json.Marshal(out)
	require.NoError(t, err)
	require.JSONEq(t, string(j), string(j2))

	// JSON decode into a fresh value of the same type and compare binary
	fresh := cloneEmpty(out)
	require.NoError(t, json.Unmarshal(j, fresh))
	b3, err := fresh.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, b, b3)
	return out
}

func cloneEmpty[T binaryJSON](v T) T {
	var x any = v
	switch x.(type) {
	case *KeyBook:
		return any(new(KeyBook)).(T)
	case *AuthoritySignature:
		return any(new(AuthoritySignature)).(T)
	case *SetSignaturePolicyKeyPageOperation:
		return any(new(SetSignaturePolicyKeyPageOperation)).(T)
	case *UpdateKeyPage:
		return any(new(UpdateKeyPage)).(T)
	}
	panic("unsupported type")
}
