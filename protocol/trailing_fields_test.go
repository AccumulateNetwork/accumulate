// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/encoding"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// baseUnmarshalKeyBook decodes a key book as the release before V2Wallops
// (d1b91dfc5) does: its generated decoder, which reads fields 1 to 5 and keeps
// the rest as extra data.
func baseUnmarshalKeyBook(data []byte) (*KeyBook, error) {
	v := new(KeyBook)
	reader := encoding.NewReader(bytes.NewReader(data))
	var vType AccountType
	if x := new(AccountType); reader.ReadEnum(1, x) {
		vType = *x
	}
	if !(v.Type() == vType) {
		return nil, fmt.Errorf("field Type: not equal: want %v, got %v", v.Type(), vType)
	}
	if x, ok := reader.ReadUrl(2); ok {
		v.Url = x
	}
	if x := new(BookType); reader.ReadEnum(3, x) {
		v.BookType = *x
	}
	reader.ReadValue(4, v.AccountAuth.UnmarshalBinaryFrom)
	if x, ok := reader.ReadUint(5); ok {
		v.PageCount = x
	}
	return v, baseFinish(reader, &v.fieldsSet, &v.extraData, fieldNames_KeyBook)
}

// baseUnmarshalAuthoritySignature decodes an authority signature as the
// release before V2Wallops does: fields 1 to 9, the rest as extra data.
func baseUnmarshalAuthoritySignature(data []byte) (*AuthoritySignature, error) {
	v := new(AuthoritySignature)
	reader := encoding.NewReader(bytes.NewReader(data))
	var vType SignatureType
	if x := new(SignatureType); reader.ReadEnum(1, x) {
		vType = *x
	}
	if !(v.Type() == vType) {
		return nil, fmt.Errorf("field Type: not equal: want %v, got %v", v.Type(), vType)
	}
	if x, ok := reader.ReadUrl(2); ok {
		v.Origin = x
	}
	if x, ok := reader.ReadUrl(3); ok {
		v.Authority = x
	}
	if x := new(VoteType); reader.ReadEnum(4, x) {
		v.Vote = *x
	}
	if x, ok := reader.ReadTxid(5); ok {
		v.TxID = x
	}
	if x, ok := reader.ReadTxid(6); ok {
		v.Cause = x
	}
	for {
		if x, ok := reader.ReadUrl(7); ok {
			v.Delegator = append(v.Delegator, x)
		} else {
			break
		}
	}
	if x, ok := reader.ReadString(8); ok {
		v.Memo = x
	}
	if x := new(AuthorityDecision); reader.ReadValue(9, x.UnmarshalBinaryFrom) {
		v.Decision = x
	}
	return v, baseFinish(reader, &v.fieldsSet, &v.extraData, fieldNames_AuthoritySignature)
}

func baseFinish(reader *encoding.Reader, fieldsSet *[]bool, extraData *[]byte, names []string) error {
	seen, err := reader.Reset(names)
	if err != nil {
		return encoding.Error{E: err}
	}
	*fieldsSet = seen
	*extraData, err = reader.ReadAll()
	if err != nil {
		return encoding.Error{E: err}
	}
	return nil
}

// trailingTail returns bytes to follow the fields that the release before
// V2Wallops decodes: random bytes, canonical encodings of the trailing fields
// with any values, and those encodings with one byte changed, inserted or
// removed.
func trailingTail(r *rand.Rand, fields ...uint) []byte {
	randomBytes := func() []byte {
		b := make([]byte, r.Intn(12))
		r.Read(b)
		return b
	}
	value := func() uint64 {
		switch r.Intn(4) {
		case 0:
			return uint64(r.Intn(8))
		case 1:
			return uint64(r.Intn(300))
		case 2:
			return r.Uint64()
		default:
			return 1 << uint(r.Intn(64))
		}
	}

	if r.Intn(4) == 0 {
		return randomBytes()
	}

	var b []byte
	for _, f := range fields {
		for n := r.Intn(4); n > 0; n-- {
			b = binary.AppendUvarint(b, uint64(f))
			b = binary.AppendUvarint(b, value())
		}
	}
	if r.Intn(3) == 0 {
		b = append(b, randomBytes()...)
	}
	if len(b) > 0 && r.Intn(2) == 0 {
		i := r.Intn(len(b))
		switch r.Intn(3) {
		case 0:
			b[i] = byte(r.Intn(256))
		case 1:
			b = append(b[:i], append([]byte{byte(r.Intn(256))}, b[i:]...)...)
		default:
			b = append(b[:i], b[i+1:]...)
		}
	}
	return b
}

// requireSameAsBase checks that the data decodes exactly when the release
// before V2Wallops decodes it, and that the decoded value encodes to what that
// release encodes: its fields followed by its extra data.
func requireSameAsBase[T interface {
	MarshalBinary() ([]byte, error)
	UnmarshalBinary([]byte) error
}](t *testing.T, data []byte, base func([]byte) (T, error), got T) (T, bool) {
	t.Helper()
	want, wantErr := base(data)
	gotErr := got.UnmarshalBinary(data)
	require.Equal(t, wantErr == nil, gotErr == nil, "%x: base error %v, error %v", data, wantErr, gotErr)
	if wantErr != nil {
		return got, false
	}

	wantBytes, err := want.MarshalBinary()
	require.NoError(t, err)
	gotBytes, err := got.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, hex.EncodeToString(wantBytes), hex.EncodeToString(gotBytes), "%x", data)
	return got, true
}

// Any data in KeyBook fields 6 and 7 (AcceptedFamilies, RequiredFamilies),
// and any other data after field 5, decodes exactly when the release before
// V2Wallops decodes it, and encodes again to the bytes that release encodes.
func TestKeyBookTrailingFieldsRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(58))
	auth := []AuthorityEntry{{Url: url.MustParse("acc://alice.acme/book")}}
	decodedFamilies := 0
	for i := 0; i < 20000; i++ {
		book := &KeyBook{BookType: BookType(r.Intn(3))}
		if r.Intn(4) > 0 {
			book.Url = url.MustParse("acc://alice.acme/book")
		}
		if r.Intn(2) == 0 {
			book.AccountAuth.Authorities = auth
		}
		if r.Intn(3) > 0 {
			book.PageCount = uint64(1 + r.Intn(5))
		}
		prefix, err := book.MarshalBinary()
		require.NoError(t, err)
		data := append(prefix, trailingTail(r, 6, 7)...)

		got, ok := requireSameAsBase(t, data, baseUnmarshalKeyBook, new(KeyBook))
		if ok && len(got.AcceptedFamilies)+len(got.RequiredFamilies) > 0 {
			decodedFamilies++
		}
	}
	require.Greater(t, decodedFamilies, 1000, "too few samples decode families")
}

// Any data in AuthoritySignature field 10 (Families), and any other data after
// field 9, decodes exactly when the release before V2Wallops decodes it, and
// encodes again to the bytes that release encodes.
func TestAuthoritySignatureTrailingFieldsRoundTrip(t *testing.T) {
	r := rand.New(rand.NewSource(58))
	decodedFamilies := 0
	for i := 0; i < 20000; i++ {
		sig := &AuthoritySignature{
			Origin:    url.MustParse("acc://alice.acme/book/1"),
			Authority: url.MustParse("acc://alice.acme/book"),
			Vote:      VoteType(r.Intn(3)),
		}
		if r.Intn(2) == 0 {
			sig.TxID = url.MustParse("acc://alice.acme/tokens").WithTxID([32]byte{1})
		}
		if r.Intn(2) == 0 {
			sig.Delegator = []*url.URL{url.MustParse("acc://bob.acme/book/1")}
		}
		if r.Intn(2) == 0 {
			sig.Memo = "memo"
		}
		if r.Intn(2) == 0 {
			sig.Decision = &AuthorityDecision{SignerVersion: 1, KeyCount: 1, AcceptThreshold: 1, Signatures: [][32]byte{{2}}}
		}
		prefix, err := sig.MarshalBinary()
		require.NoError(t, err)
		data := append(prefix, trailingTail(r, 10)...)

		got, ok := requireSameAsBase(t, data, baseUnmarshalAuthoritySignature, new(AuthoritySignature))
		if ok && len(got.Families) > 0 {
			decodedFamilies++
		}
	}
	require.Greater(t, decodedFamilies, 1000, "too few samples decode families")
}

// Specific tails: a value without a family decodes into the field; data that
// the trailing fields cannot reproduce stays extra data, as the release before
// V2Wallops keeps it.
func TestKeyBookTrailingFieldsExamples(t *testing.T) {
	prefix, err := (&KeyBook{Url: url.MustParse("acc://alice.acme/book"), PageCount: 1}).MarshalBinary()
	require.NoError(t, err)

	cases := []struct {
		name     string
		tail     string
		accepted []SignatureFamily
		required []SignatureFamily
		extra    string
	}{
		{"value without a family", "067f", []SignatureFamily{127}, nil, ""},
		{"slhdsa", "0606", []SignatureFamily{SignatureFamilySLHDSA}, nil, ""},
		{"both fields", "0601060507ff01", []SignatureFamily{1, 5}, []SignatureFamily{255}, ""},
		{"unknown and duplicates", "0600060007000700", []SignatureFamily{0, 0}, []SignatureFamily{0, 0}, ""},
		{"later field", "06010801", []SignatureFamily{1}, nil, "0801"},
		{"truncated value", "06", nil, nil, "06"},
		{"largest value", "06ffffffffffffffffff01", []SignatureFamily{1<<64 - 1}, nil, ""},
		{"value overflows", "06ffffffffffffffffffff01", nil, nil, "06ffffffffffffffffffff01"},
		{"value not minimal", "068100", nil, nil, "068100"},
		{"fields out of order", "07010601", nil, nil, "07010601"},
		{"field number 33", "2101", nil, nil, "2101"},
		{"earlier field", "0301", nil, nil, "0301"},
		{"empty object marker", "80", nil, nil, "80"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tail, err := hex.DecodeString(c.tail)
			require.NoError(t, err)
			data := append(bytes.Clone(prefix), tail...)
			got, ok := requireSameAsBase(t, data, baseUnmarshalKeyBook, new(KeyBook))
			require.True(t, ok)
			require.Equal(t, c.accepted, got.AcceptedFamilies)
			require.Equal(t, c.required, got.RequiredFamilies)
			require.Equal(t, c.extra, hex.EncodeToString(got.extraData))
		})
	}

	// Field 5 absent: the release before V2Wallops reads the field number
	// that follows field 4, so a field number above 32 fails for both
	prefix, err = (&KeyBook{Url: url.MustParse("acc://alice.acme/book")}).MarshalBinary()
	require.NoError(t, err)
	for _, tail := range []string{"067f", "2101", "06", "8001"} {
		b, err := hex.DecodeString(tail)
		require.NoError(t, err)
		requireSameAsBase(t, append(bytes.Clone(prefix), b...), baseUnmarshalKeyBook, new(KeyBook))
	}
}

// A key book or a vote decoded from a stream reads the same trailing fields
// as one decoded from a byte slice.
func TestTrailingFieldsFromReader(t *testing.T) {
	data, err := (&KeyBook{Url: url.MustParse("acc://alice.acme/book"), PageCount: 1}).MarshalBinary()
	require.NoError(t, err)
	data = append(data, 0x06, 0x7f, 0x07, 0x01)
	book := new(KeyBook)
	require.NoError(t, book.UnmarshalBinaryFrom(io.MultiReader(bytes.NewReader(data))))
	require.Equal(t, []SignatureFamily{127}, book.AcceptedFamilies)
	require.Equal(t, []SignatureFamily{1}, book.RequiredFamilies)
	b, err := book.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, data, b)
}
