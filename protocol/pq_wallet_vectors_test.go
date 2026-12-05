// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol_test

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudflare/circl/sign/mldsa/mldsa87"
	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	"golang.org/x/text/unicode/norm"
)

// pqWalletVectorsFile holds the wallet developer vectors of
// docs/developer/post-quantum-wallets.md. Set PQ_WALLET_VECTORS_UPDATE=1 to
// rewrite it.
const pqWalletVectorsFile = "testdata/pq-wallet-vectors.json"

type pqwVectors struct {
	Comment         string               `json:"comment"`
	Constants       pqwConstants         `json:"constants"`
	Derivation      []pqwDerivation      `json:"derivation"`
	KeyText         []pqwKeyText         `json:"keyText"`
	FeeTemplate     pqwFeeTemplate       `json:"feeTemplate"`
	Fees            []pqwFee             `json:"fees"`
	FeeExamples     []pqwFeeExample      `json:"feeExamples"`
	NegativeSigning []pqwNegativeSigning `json:"negativeSigning"`
	Encodings       []pqwEncoding        `json:"encodings"`
}

type pqwNamedValue struct {
	Name  string `json:"name"`
	Value uint64 `json:"value"`
}

type pqwConstants struct {
	ID                   string          `json:"id"`
	SignatureTypes       []pqwNamedValue `json:"signatureTypes"`
	SignatureFamilies    []pqwNamedValue `json:"signatureFamilies"`
	ExecutorVersions     []pqwNamedValue `json:"executorVersions"`
	KeyPageOperations    []pqwNamedValue `json:"keyPageOperations"`
	MLDSA87Context       string          `json:"mldsa87Context"`
	MLDSA87ContextHex    string          `json:"mldsa87ContextHex"`
	SLHDSAContext        string          `json:"slhdsaContext"`
	SLHDSAContextHex     string          `json:"slhdsaContextHex"`
	MLDSA87PublicKeySize int             `json:"mldsa87PublicKeySize"`
	MLDSA87SignatureSize int             `json:"mldsa87SignatureSize"`
	MLDSA87SeedSize      int             `json:"mldsa87SeedSize"`
	SLHDSAPublicKeySize  int             `json:"slhdsaPublicKeySize"`
	SLHDSASignatureSize  int             `json:"slhdsaSignatureSize"`
	SLHDSAPrivateKeySize int             `json:"slhdsaPrivateKeySize"`
	FixedSizeMLDSA87     int             `json:"fixedSizeMldsa87"`
	FixedSizeSLHDSA      int             `json:"fixedSizeSlhdsa"`
	SignatureSizeMax     int             `json:"signatureSizeMax"`
	DelegationDepthLimit int             `json:"delegationDepthLimit"`
	TransactionSizeMax   int             `json:"transactionSizeMax"`
	FeeSignatureUnits    uint64          `json:"feeSignatureUnits"`
	FeeUnitsPerCredit    uint64          `json:"feeUnitsPerCredit"`
}

type pqwDerivation struct {
	ID               string `json:"id"`
	Note             string `json:"note,omitempty"`
	Mnemonic         string `json:"mnemonic"`
	Passphrase       string `json:"passphrase"`
	BIP39Seed        string `json:"bip39Seed"`
	Scheme           string `json:"scheme"`
	MasterHMACKey    string `json:"masterHmacKey"`
	MasterK          string `json:"masterK"`
	MasterC          string `json:"masterC"`
	Path             string `json:"path"`
	KeyType          string `json:"keyType"`
	PrivateKey       string `json:"privateKey"`
	PublicKey        string `json:"publicKey"`
	KeyHash          string `json:"keyHash"`
	PublicKeyText    string `json:"publicKeyText"`
	PrivateKeyText   string `json:"privateKeyText"`
	LiteIdentity     string `json:"liteIdentity"`
	LiteTokenAccount string `json:"liteTokenAccount"`
}

type pqwKeyText struct {
	ID               string `json:"id"`
	Note             string `json:"note,omitempty"`
	KeyType          string `json:"keyType"`
	SkSeed           string `json:"skSeed,omitempty"`
	SkPrf            string `json:"skPrf,omitempty"`
	PkSeed           string `json:"pkSeed,omitempty"`
	PrivateKey       string `json:"privateKey"`
	PublicKey        string `json:"publicKey,omitempty"`
	KeyHash          string `json:"keyHash,omitempty"`
	PublicKeyText    string `json:"publicKeyText,omitempty"`
	PrivateKeyText   string `json:"privateKeyText"`
	LiteIdentity     string `json:"liteIdentity,omitempty"`
	LiteTokenAccount string `json:"liteTokenAccount,omitempty"`
	ExpectedError    string `json:"expectedError,omitempty"`
}

type pqwFeeTemplate struct {
	Note            string `json:"note"`
	Signer          string `json:"signer"`
	SignerVersion   uint64 `json:"signerVersion"`
	Timestamp       uint64 `json:"timestamp"`
	TransactionHash string `json:"transactionHash"`
	KeyAndSigFill   string `json:"keyAndSignatureFill"`
	MemoFill        string `json:"memoFill"`
	DataFill        string `json:"dataFill"`
}

type pqwFee struct {
	ID            string   `json:"id"`
	Source        string   `json:"source"`
	SignatureType string   `json:"signatureType"`
	MemoLength    int      `json:"memoLength"`
	DataLength    int      `json:"dataLength"`
	Delegators    []string `json:"delegators,omitempty"`
	S             int      `json:"S"`
	F             int      `json:"F"`
	V             int      `json:"V"`
	L             int      `json:"L"`
	Chunks        int      `json:"chunks"`
	Valid         bool     `json:"valid"`
	FeeUnits      uint64   `json:"feeUnits,omitempty"`
	FeeCredits    string   `json:"feeCredits,omitempty"`
	Error         string   `json:"error,omitempty"`
}

type pqwFeeSigner struct {
	SignatureType     string `json:"signatureType"`
	Role              string `json:"role"`
	SignatureFeeUnits uint64 `json:"signatureFeeUnits"`
	ChargedUnits      uint64 `json:"chargedUnits"`
}

type pqwFeeExample struct {
	ID                  string         `json:"id"`
	Source              string         `json:"source"`
	Transaction         string         `json:"transaction"`
	TransactionSize     int            `json:"transactionSize"`
	TransactionFeeUnits uint64         `json:"transactionFeeUnits"`
	Signers             []pqwFeeSigner `json:"signers"`
	TotalUnits          uint64         `json:"totalUnits"`
	TotalCredits        string         `json:"totalCredits"`
}

type pqwExpected struct {
	VerifiesUnderProtocol *bool  `json:"verifiesUnderProtocol,omitempty"`
	StructuralCheck       string `json:"structuralCheck,omitempty"`
	Initiates             *bool  `json:"initiates,omitempty"`
	MerkleInitiator       string `json:"merkleInitiator,omitempty"`
	Status                string `json:"status,omitempty"`
	Code                  uint64 `json:"code,omitempty"`
	Error                 string `json:"error,omitempty"`
	Client                string `json:"client"`
}

type pqwNegativeSigning struct {
	ID                    string      `json:"id"`
	Algorithm             string      `json:"algorithm"`
	Mistake               string      `json:"mistake"`
	BaseVector            string      `json:"baseVector"`
	Transaction           string      `json:"transaction,omitempty"`
	MetadataHash          string      `json:"metadataHash,omitempty"`
	TransactionHash       string      `json:"transactionHash,omitempty"`
	SignedMessage         string      `json:"signedMessage,omitempty"`
	SignedContext         *string     `json:"signedContext,omitempty"`
	PreHash               string      `json:"preHash,omitempty"`
	InternalMessage       string      `json:"internalMessage,omitempty"`
	Signature             string      `json:"signature,omitempty"`
	Mutation              string      `json:"mutation,omitempty"`
	SignatureBinaryLength int         `json:"signatureBinaryLength,omitempty"`
	SignatureBinarySha256 string      `json:"signatureBinarySha256,omitempty"`
	Expected              pqwExpected `json:"expected"`
}

type pqwEncoding struct {
	ID           string          `json:"id"`
	Description  string          `json:"description"`
	Kind         string          `json:"kind"`
	Binary       string          `json:"binary"`
	BinarySha256 string          `json:"binarySha256"`
	JSON         json.RawMessage `json:"json"`
	Expected     string          `json:"expected,omitempty"`
}

// ---- Derivation helpers (AIP-057 section 5, SLIP-10, BIP-32, BIP-39) ----

const pqwHardened = uint32(0x80000000)

func pqwHMAC512(key, data []byte) (k, c []byte) {
	h := hmac.New(sha512.New, key)
	h.Write(data)
	i := h.Sum(nil)
	return i[:32], i[32:]
}

// pqwBIP39Seed is the BIP-39 mnemonic-to-seed step: PBKDF2-HMAC-SHA512 with
// 2048 iterations over the NFKD mnemonic, salt "mnemonic" || NFKD passphrase.
func pqwBIP39Seed(t testing.TB, mnemonic, passphrase string) []byte {
	seed, err := pbkdf2.Key(sha512.New, norm.NFKD.String(mnemonic), []byte("mnemonic"+norm.NFKD.String(passphrase)), 2048, 64)
	require.NoError(t, err)
	return seed
}

func pqwParsePath(t testing.TB, path string) []uint32 {
	parts := strings.Split(path, "/")
	require.Equal(t, "m", parts[0])
	var out []uint32
	for _, p := range parts[1:] {
		var h uint32
		if strings.HasSuffix(p, "'") {
			h = pqwHardened
			p = strings.TrimSuffix(p, "'")
		}
		n, err := strconv.ParseUint(p, 10, 31)
		require.NoError(t, err)
		out = append(out, uint32(n)+h)
	}
	return out
}

func pqwSer32(i uint32) []byte { return binary.BigEndian.AppendUint32(nil, i) }

// pqwDeriveHardenedOnly implements the AIP-057 section 5 tree (master key
// "ML-DSA-87 seed") and the SLIP-10 Ed25519 tree (master key "ed25519 seed"):
// child I = HMAC-SHA512(c, 0x00 || k || ser32(i)) with every i hardened.
func pqwDeriveHardenedOnly(t testing.TB, masterKey string, seed []byte, path []uint32) (mk, mc, k []byte) {
	mk, mc = pqwHMAC512([]byte(masterKey), seed)
	k, c := mk, mc
	for _, i := range path {
		require.GreaterOrEqual(t, i, pqwHardened, "every level must be hardened")
		k, c = pqwHMAC512(c, append(append([]byte{0}, k...), pqwSer32(i)...))
	}
	return mk, mc, k
}

// pqwDeriveSecp256k1 implements BIP-32 private derivation on secp256k1
// (master key "Bitcoin seed").
func pqwDeriveSecp256k1(t testing.TB, seed []byte, path []uint32) (mk, mc, k []byte) {
	mk, mc = pqwHMAC512([]byte("Bitcoin seed"), seed)
	k, c := mk, mc
	for _, i := range path {
		var data []byte
		if i >= pqwHardened {
			data = append([]byte{0}, k...)
		} else {
			data = secp256k1.PrivKeyFromBytes(k).PubKey().SerializeCompressed()
		}
		il, ir := pqwHMAC512(c, append(data, pqwSer32(i)...))
		var a, b secp256k1.ModNScalar
		require.False(t, a.SetByteSlice(il), "IL >= n")
		require.False(t, b.SetByteSlice(k), "k >= n")
		a.Add(&b)
		require.False(t, a.IsZero(), "child key is zero")
		kb := a.Bytes()
		k, c = kb[:], ir
	}
	return mk, mc, k
}

func pqwDerive(t testing.TB, id, note, mnemonic, passphrase, path string, typ SignatureType) pqwDerivation {
	seed := pqwBIP39Seed(t, mnemonic, passphrase)
	p := pqwParsePath(t, path)
	var scheme, master string
	var mk, mc, k []byte
	switch typ {
	case SignatureTypeMLDSA87:
		scheme, master = "AIP-057 section 5 (SLIP-10 style, HMAC-SHA512 only, hardened only)", "ML-DSA-87 seed"
		mk, mc, k = pqwDeriveHardenedOnly(t, master, seed, p)
	case SignatureTypeED25519:
		scheme, master = "SLIP-10 ed25519 (hardened only)", "ed25519 seed"
		mk, mc, k = pqwDeriveHardenedOnly(t, master, seed, p)
	default:
		scheme, master = "BIP-32 secp256k1", "Bitcoin seed"
		mk, mc, k = pqwDeriveSecp256k1(t, seed, p)
	}

	sk, err := address.FromPrivateKeyBytes(k, typ)
	require.NoError(t, err)
	kh, err := PublicKeyHash(sk.PublicKey.Key, typ)
	require.NoError(t, err)
	lite := LiteAuthorityForKey(sk.PublicKey.Key, typ)
	lta, err := LiteTokenAddressFromHash(kh, "acc://ACME")
	require.NoError(t, err)
	require.Equal(t, lite.Authority, lta.Authority)

	return pqwDerivation{
		ID:               id,
		Note:             note,
		Mnemonic:         mnemonic,
		Passphrase:       passphrase,
		BIP39Seed:        hex.EncodeToString(seed),
		Scheme:           scheme,
		MasterHMACKey:    master,
		MasterK:          hex.EncodeToString(mk),
		MasterC:          hex.EncodeToString(mc),
		Path:             path,
		KeyType:          typ.String(),
		PrivateKey:       hex.EncodeToString(k),
		PublicKey:        hex.EncodeToString(sk.PublicKey.Key),
		KeyHash:          hex.EncodeToString(kh),
		PublicKeyText:    sk.PublicKey.String(),
		PrivateKeyText:   sk.String(),
		LiteIdentity:     lite.String(),
		LiteTokenAccount: lta.String(),
	}
}

const (
	pqwMnemonicAIP057 = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	pqwMnemonic12     = "legal winner thank year wave sausage worth useful legal winner thank yellow"
	pqwMnemonic24     = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon art"
)

func pqwBuildDerivation(t testing.TB) []pqwDerivation {
	const testOnly = "Public test mnemonic; never use it for funds."
	return []pqwDerivation{
		pqwDerive(t, "derive-mldsa87-aip057-0", "AIP-057 Test cases, wallet derivation. "+testOnly, pqwMnemonicAIP057, "", "m/44'/281'/0'/0'/0'", SignatureTypeMLDSA87),
		pqwDerive(t, "derive-mldsa87-aip057-1", testOnly, pqwMnemonicAIP057, "", "m/44'/281'/0'/0'/1'", SignatureTypeMLDSA87),
		pqwDerive(t, "derive-mldsa87-aip057-2", testOnly, pqwMnemonicAIP057, "", "m/44'/281'/0'/0'/2'", SignatureTypeMLDSA87),
		pqwDerive(t, "derive-mldsa87-12word-0", "Second 12-word mnemonic (BIP-39 reference vector entropy 7f..7f). "+testOnly, pqwMnemonic12, "", "m/44'/281'/0'/0'/0'", SignatureTypeMLDSA87),
		pqwDerive(t, "derive-mldsa87-passphrase-0", "24-word mnemonic with passphrase TREZOR (BIP-39 reference vector entropy 00..00). The reference wallet always uses an empty passphrase; this vector checks a BIP-39 implementation that supports one. "+testOnly, pqwMnemonic24, "TREZOR", "m/44'/281'/0'/0'/0'", SignatureTypeMLDSA87),
		pqwDerive(t, "derive-ed25519-0", "Same mnemonic and path as derive-mldsa87-aip057-0; the key is unrelated. "+testOnly, pqwMnemonicAIP057, "", "m/44'/281'/0'/0'/0'", SignatureTypeED25519),
		pqwDerive(t, "derive-ed25519-1", testOnly, pqwMnemonicAIP057, "", "m/44'/281'/0'/0'/1'", SignatureTypeED25519),
		pqwDerive(t, "derive-eth-0", "Default ETH path; the public key is the 65-byte uncompressed point. "+testOnly, pqwMnemonicAIP057, "", "m/44'/60'/0'/0/0", SignatureTypeETH),
		pqwDerive(t, "derive-btc-0", "Default BTC path; the public key is the 33-byte compressed point. "+testOnly, pqwMnemonicAIP057, "", "m/44'/0'/0'/0/0", SignatureTypeBTC),
		pqwDerive(t, "derive-rcd1-0", "Default Factoid path: BIP-32 secp256k1 derivation, the 32-byte result used as an Ed25519 seed. "+testOnly, pqwMnemonicAIP057, "", "m/44'/131'/0'/0/0", SignatureTypeRCD1),
	}
}

// ---- Key text ----

func pqwBuildKeyText(t testing.TB) []pqwKeyText {
	seed := make([]byte, MLDSA87SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	pk, err := MLDSA87KeyFromSeed(seed)
	require.NoError(t, err)
	kh := sha256.Sum256(pk)
	lta, err := LiteTokenAddressFromHash(kh[:], "acc://ACME")
	require.NoError(t, err)
	ml := pqwKeyText{
		ID:               "keytext-mldsa87-0",
		Note:             "The key of mldsa87-vectors.json (seed 00..1f).",
		KeyType:          SignatureTypeMLDSA87.String(),
		PrivateKey:       hex.EncodeToString(seed),
		PublicKey:        hex.EncodeToString(pk),
		KeyHash:          hex.EncodeToString(kh[:]),
		PublicKeyText:    address.FormatAC4(kh[:]),
		PrivateKeyText:   address.FormatAS4(seed),
		LiteIdentity:     LiteAuthorityForHash(kh[:]).String(),
		LiteTokenAccount: lta.String(),
	}

	seeds := make([]byte, 96)
	for i := range seeds {
		seeds[i] = byte(i)
	}
	sk, err := SLHDSAShake256sKeyFromSeeds(seeds)
	require.NoError(t, err)
	spk, err := SLHDSAShake256sPublicKey(sk)
	require.NoError(t, err)
	skh := sha256.Sum256(spk)
	slta, err := LiteTokenAddressFromHash(skh[:], "acc://ACME")
	require.NoError(t, err)
	sl := pqwKeyText{
		ID:               "keytext-slhdsa-0",
		Note:             "The key of slhdsa-shake256s-vectors.json (SK.seed, SK.prf, PK.seed = bytes 00..5f). The private key is SK.seed || SK.prf || PK.seed || PK.root.",
		KeyType:          SignatureTypeSLHDSAShake256s.String(),
		SkSeed:           hex.EncodeToString(seeds[0:32]),
		SkPrf:            hex.EncodeToString(seeds[32:64]),
		PkSeed:           hex.EncodeToString(seeds[64:96]),
		PrivateKey:       hex.EncodeToString(sk),
		PublicKey:        hex.EncodeToString(spk),
		KeyHash:          hex.EncodeToString(skh[:]),
		PublicKeyText:    address.FormatAC5(skh[:]),
		PrivateKeyText:   address.FormatAS5(sk),
		LiteIdentity:     LiteAuthorityForHash(skh[:]).String(),
		LiteTokenAccount: slta.String(),
	}

	bad := bytes.Clone(sk)
	bad[len(bad)-1] ^= 0x01
	_, err = SLHDSAShake256sPublicKey(bad)
	require.Error(t, err)
	badText := address.FormatAS5(bad)
	_, err2 := address.Parse(badText)
	require.Error(t, err2)
	br := pqwKeyText{
		ID:             "keytext-slhdsa-bad-root",
		Note:           "keytext-slhdsa-0 with the last byte of PK.root XORed with 0x01. Import MUST recompute PK.root from the three seeds and reject the key.",
		KeyType:        SignatureTypeSLHDSAShake256s.String(),
		PrivateKey:     hex.EncodeToString(bad),
		PrivateKeyText: badText,
		ExpectedError:  err.Error(),
	}
	return []pqwKeyText{ml, sl, br}
}

// ---- Fees ----

var pqwFeeTimestamp uint64 = 1764547200000 // 2025-12-01T00:00:00Z in ms, a 6-byte varint

func pqwFeeTxnHash() [32]byte {
	var h [32]byte
	for i := range h {
		h[i] = 0x11
	}
	return h
}

func pqwFeeSig(t testing.TB, typ SignatureType, memo, data int, delegators []string) Signature {
	var m string
	if memo > 0 {
		m = strings.Repeat("a", memo)
	}
	var d []byte
	if data > 0 {
		d = bytes.Repeat([]byte{'d'}, data)
	}
	signer := AccountUrl("alice", "book", "1")
	var sig Signature
	switch typ {
	case SignatureTypeMLDSA87:
		sig = &MLDSA87Signature{PublicKey: make([]byte, MLDSA87PublicKeySize), Signature: make([]byte, MLDSA87SignatureSize), Signer: signer, SignerVersion: 1, Timestamp: pqwFeeTimestamp, TransactionHash: pqwFeeTxnHash(), Memo: m, Data: d}
	case SignatureTypeSLHDSAShake256s:
		sig = &SLHDSAShake256sSignature{PublicKey: make([]byte, SLHDSAShake256sPublicKeySize), Signature: make([]byte, SLHDSAShake256sSignatureSize), Signer: signer, SignerVersion: 1, Timestamp: pqwFeeTimestamp, TransactionHash: pqwFeeTxnHash(), Memo: m, Data: d}
	case SignatureTypeED25519:
		sig = &ED25519Signature{PublicKey: make([]byte, ed25519.PublicKeySize), Signature: make([]byte, ed25519.SignatureSize), Signer: signer, SignerVersion: 1, Timestamp: pqwFeeTimestamp, TransactionHash: pqwFeeTxnHash(), Memo: m, Data: d}
	default:
		t.Fatalf("unsupported type %v", typ)
	}
	for _, del := range delegators {
		u, err := url.Parse(del)
		require.NoError(t, err)
		sig = &DelegatedSignature{Signature: sig, Delegator: u}
	}
	return sig
}

func pqwCredits(units uint64) string { return fmt.Sprintf("%d.%02d", units/100, units%100) }

type pqwFeeRow struct {
	id, source string
	typ        SignatureType
	memo, data int
	delegators []string
	// Expected values from the AIP texts
	s, v, chunks, l int
	fee             uint64
	valid           bool
}

var pqwBobCarol = []string{"acc://bob.acme/book/1", "acc://carol.acme/book/1"}

var pqwFeeRows = []pqwFeeRow{
	{"fee-mldsa87-no-memo", "AIP-057 7.2", SignatureTypeMLDSA87, 0, 0, nil, 7294, 75, 29, 0, 29, true},
	{"fee-mldsa87-memo-300", "AIP-057 7.2", SignatureTypeMLDSA87, 300, 0, nil, 7597, 378, 30, 0, 30, true},
	{"fee-mldsa87-one-delegation", "AIP-057 7.2", SignatureTypeMLDSA87, 0, 0, pqwBobCarol[:1], 7322, 103, 29, 1, 30, true},
	{"fee-mldsa87-two-delegations", "AIP-057 7.2", SignatureTypeMLDSA87, 0, 0, pqwBobCarol, 7352, 133, 29, 2, 31, true},
	{"fee-ed25519-no-memo", "AIP-057 7.2", SignatureTypeED25519, 0, 0, nil, 169, 169, 1, 0, 1, true},
	{"fee-ed25519-memo-300", "AIP-057 7.2", SignatureTypeED25519, 300, 0, nil, 472, 472, 2, 0, 2, true},
	{"fee-ed25519-one-delegation", "AIP-057 7.2", SignatureTypeED25519, 0, 0, pqwBobCarol[:1], 197, 197, 1, 1, 2, true},
	{"fee-ed25519-two-delegations", "AIP-057 7.2", SignatureTypeED25519, 0, 0, pqwBobCarol, 227, 227, 1, 2, 3, true},
	{"fee-mldsa87-boundary-s7424", "AIP-057 7.2 boundaries", SignatureTypeMLDSA87, 63, 63, nil, 7424, 205, 29, 0, 29, true},
	{"fee-mldsa87-boundary-s7425", "AIP-057 7.2 boundaries", SignatureTypeMLDSA87, 128, 0, nil, 7425, 206, 30, 0, 30, true},
	{"fee-mldsa87-memo-946", "AIP-057 7.2 boundaries", SignatureTypeMLDSA87, 946, 0, nil, 8243, 1024, 33, 0, 33, true},
	{"fee-mldsa87-memo-947", "AIP-057 7.2 boundaries", SignatureTypeMLDSA87, 947, 0, nil, 8244, 1025, 33, 0, 0, false},
	{"fee-slhdsa-no-memo", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 0, 0, nil, 29931, 75, 117, 0, 117, true},
	{"fee-slhdsa-memo-300", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 300, 0, nil, 30234, 378, 119, 0, 119, true},
	{"fee-slhdsa-one-delegation", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 0, 0, pqwBobCarol[:1], 29960, 104, 118, 1, 119, true},
	{"fee-slhdsa-two-delegations", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 0, 0, pqwBobCarol, 29991, 135, 118, 2, 120, true},
	{"fee-slhdsa-memo-946", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 946, 0, nil, 30880, 1024, 121, 0, 121, true},
	{"fee-slhdsa-memo-947", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 947, 0, nil, 30881, 1025, 121, 0, 0, false},
	{"fee-slhdsa-boundary-s29952", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 19, 0, nil, 29952, 96, 117, 0, 117, true},
	{"fee-slhdsa-boundary-s29953", "AIP-061 8.2", SignatureTypeSLHDSAShake256s, 20, 0, nil, 29953, 97, 118, 0, 118, true},
	{"fee-ed25519-boundary-s256", "AIP-057 7.1 (classical unchanged)", SignatureTypeED25519, 85, 0, nil, 256, 256, 1, 0, 1, true},
	{"fee-ed25519-boundary-s257", "AIP-057 7.1 (classical unchanged)", SignatureTypeED25519, 86, 0, nil, 257, 257, 2, 0, 2, true},
	{"fee-ed25519-boundary-v1024", "AIP-057 6.2 (classical unchanged)", SignatureTypeED25519, 852, 0, nil, 1024, 1024, 4, 0, 4, true},
	{"fee-ed25519-boundary-v1025", "AIP-057 6.2 (classical unchanged)", SignatureTypeED25519, 853, 0, nil, 1025, 1025, 5, 0, 0, false},
}

func pqwBuildFees(t testing.TB) []pqwFee {
	fs := new(FeeSchedule)
	var out []pqwFee
	for _, r := range pqwFeeRows {
		sig := pqwFeeSig(t, r.typ, r.memo, r.data, r.delegators)
		b, err := sig.MarshalBinary()
		require.NoError(t, err)
		f := SignatureFixedSize(r.typ)
		chunks := (len(b) + 255) / 256
		row := pqwFee{
			ID:            r.id,
			Source:        r.source,
			SignatureType: r.typ.String(),
			MemoLength:    r.memo,
			DataLength:    r.data,
			Delegators:    r.delegators,
			S:             len(b),
			F:             f,
			V:             len(b) - f,
			L:             len(r.delegators),
			Chunks:        chunks,
		}
		fee, err := fs.ComputeSignatureFeeForVersion(sig, ExecutorVersionV2Wallops)
		if err == nil {
			row.Valid = true
			row.FeeUnits = uint64(fee)
			row.FeeCredits = pqwCredits(uint64(fee))
		} else {
			require.Equal(t, errors.BadRequest, errors.Code(err))
			row.Error = err.Error()
		}

		// The AIP tables
		require.Equal(t, r.s, row.S, r.id)
		require.Equal(t, r.v, row.V, r.id)
		require.Equal(t, r.chunks, row.Chunks, r.id)
		require.Equal(t, r.l, row.L, r.id)
		require.Equal(t, r.valid, row.Valid, r.id)
		require.Equal(t, r.fee, row.FeeUnits, r.id)
		if row.Valid {
			require.Equal(t, uint64(row.Chunks+row.L), row.FeeUnits, r.id)
		}
		out = append(out, row)
	}
	return out
}

func pqwBuildFeeExamples(t testing.TB) []pqwFeeExample {
	fs := new(FeeSchedule)
	txn := new(Transaction)
	txn.Header.Principal = AccountUrl("alice", "tokens")
	txn.Header.Initiator = pqwFeeTxnHash()
	txn.Body = &SendTokens{To: []*TokenRecipient{{Url: AccountUrl("bob", "tokens"), Amount: *big.NewInt(1)}}}
	tb, err := txn.MarshalBinary()
	require.NoError(t, err)
	require.LessOrEqual(t, len(tb), 256)
	txFee, err := fs.ComputeTransactionFee(txn)
	require.NoError(t, err)
	require.Equal(t, Fee(300), txFee)

	sigFee := func(typ SignatureType) uint64 {
		f, err := fs.ComputeSignatureFeeForVersion(pqwFeeSig(t, typ, 0, 0, nil), ExecutorVersionV2Wallops)
		require.NoError(t, err)
		return uint64(f)
	}
	initiator := func(typ SignatureType) pqwFeeSigner {
		f := sigFee(typ)
		return pqwFeeSigner{typ.String(), "initiator", f, f + uint64(txFee) - uint64(FeeSignature)}
	}
	secondary := func(typ SignatureType) pqwFeeSigner {
		f := sigFee(typ)
		return pqwFeeSigner{typ.String(), "secondary", f, f}
	}
	ex := func(id, source string, want uint64, signers ...pqwFeeSigner) pqwFeeExample {
		var total uint64
		for _, s := range signers {
			total += s.ChargedUnits
		}
		require.Equal(t, want, total, id)
		return pqwFeeExample{id, source, hex.EncodeToString(tb), len(tb), uint64(txFee), signers, total, pqwCredits(total)}
	}
	ml, sl, ed := SignatureTypeMLDSA87, SignatureTypeSLHDSAShake256s, SignatureTypeED25519
	return []pqwFeeExample{
		ex("fee-example-initiator-mldsa87", "AIP-057 7.2", 328, initiator(ml)),
		ex("fee-example-initiator-ed25519", "AIP-057 7.2", 300, initiator(ed)),
		ex("fee-example-multisig-mldsa87", "AIP-057 7.2", 386, initiator(ml), secondary(ml), secondary(ml)),
		ex("fee-example-multisig-ed25519", "AIP-057 7.2", 302, initiator(ed), secondary(ed), secondary(ed)),
		ex("fee-example-initiator-slhdsa", "AIP-061 8.2", 416, initiator(sl)),
		ex("fee-example-mldsa87-and-slhdsa", "AIP-061 8.2", 445, initiator(ml), secondary(sl)),
	}
}

// ---- Negative signing ----

type pqwPublished struct {
	Cases []struct {
		Name            string `json:"name"`
		Transaction     string `json:"transaction"`
		MetadataHash    string `json:"metadataHash"`
		TransactionHash string `json:"transactionHash"`
		SigningHash     string `json:"signingHash"`
		SignatureBinary string `json:"signatureBinary"`
	} `json:"cases"`
}

func pqwUnhex(t testing.TB, s string) []byte {
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// pqwBase loads the undelegated case of an existing vectors file.
func pqwBase(t testing.TB, file string) (KeySignature, *Transaction, []byte, []byte, []byte) {
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	var v pqwPublished
	require.NoError(t, json.Unmarshal(b, &v))
	c := v.Cases[0]
	require.Equal(t, "undelegated", c.Name)
	txn := new(Transaction)
	require.NoError(t, txn.UnmarshalBinary(pqwUnhex(t, c.Transaction)))
	sig, err := UnmarshalSignature(pqwUnhex(t, c.SignatureBinary))
	require.NoError(t, err)
	return sig.(KeySignature), txn, pqwUnhex(t, c.MetadataHash), pqwUnhex(t, c.TransactionHash), pqwUnhex(t, c.SigningHash)
}

func pqwBool(b bool) *bool    { return &b }
func pqwStr(s string) *string { return &s }

func pqwWithSignature(sig KeySignature, raw []byte) KeySignature {
	switch s := sig.(type) {
	case *MLDSA87Signature:
		c := s.Copy()
		c.Signature = raw
		return c
	case *SLHDSAShake256sSignature:
		c := s.Copy()
		c.Signature = raw
		return c
	}
	panic("unsupported")
}

func pqwPrehashOID() []byte {
	// DER of OID 2.16.840.1.101.3.4.2.1 (SHA-256)
	return []byte{0x06, 0x09, 0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x01}
}

func pqwInternal(prefix byte, ctx, msg []byte) []byte {
	return append(append([]byte{prefix, byte(len(ctx))}, ctx...), msg...)
}

const (
	pqwClientCrypto = "A wallet that produces this signature has the bug named in mistake. Its verify-before-release check (ML-DSA.Verify or SLH-DSA.Verify of M under the protocol context) MUST fail, and the wallet MUST NOT submit it."
	pqwClientLength = "The wallet MUST NOT build or submit it. A decoder MAY accept it; the pre-submission structural check MUST reject it."
)

func pqwBuildNegative(t testing.TB) []pqwNegativeSigning {
	var out []pqwNegativeSigning
	cryptoFail := func(sig KeySignature, txn *Transaction) pqwExpected {
		require.False(t, VerifyUserSignature(sig.(UserSignature), txn))
		require.NoError(t, CheckUserSignatureStructure(sig))
		return pqwExpected{
			VerifiesUnderProtocol: pqwBool(false),
			StructuralCheck:       "pass",
			Status:                errors.Unauthenticated.String(),
			Code:                  uint64(errors.Unauthenticated),
			Error:                 "invalid signature",
			Client:                pqwClientCrypto,
		}
	}

	// ML-DSA-87
	{
		const base = "mldsa87-vectors.json#undelegated"
		sig, txn, hmd, htx, m := pqwBase(t, mldsa87VectorsFile)
		seed := make([]byte, 32)
		for i := range seed {
			seed[i] = byte(i)
		}
		pk, sk := mldsa87.NewKeyFromSeed((*[32]byte)(seed))
		ctx := MLDSA87Context()
		sign := func(msg, c []byte) []byte {
			out := make([]byte, MLDSA87SignatureSize)
			require.NoError(t, mldsa87.SignTo(sk, msg, c, false, out))
			require.True(t, mldsa87.Verify(pk, msg, c, out))
			return out
		}
		add := func(id, mistake string, msg, c []byte, internal []byte) {
			raw := sign(msg, c)
			out = append(out, pqwNegativeSigning{
				ID: id, Algorithm: "ML-DSA-87", Mistake: mistake, BaseVector: base,
				SignedMessage: hex.EncodeToString(msg), SignedContext: pqwStr(string(c)),
				InternalMessage: hex.EncodeToString(internal),
				Signature:       hex.EncodeToString(raw),
				Expected:        cryptoFail(pqwWithSignature(sig, raw), txn),
			})
		}
		add("neg-mldsa87-empty-context", "pure ML-DSA-87 over M with the empty context", m, nil, pqwInternal(0, nil, m))
		v2 := []byte("accumulate/sig/v2")
		add("neg-mldsa87-wrong-context", "pure ML-DSA-87 over M with context accumulate/sig/v2", m, v2, pqwInternal(0, v2, m))
		add("neg-mldsa87-slhdsa-context", "pure ML-DSA-87 over M with the SLH-DSA context accumulate/sig/slhdsa/v1", m, SLHDSAContext(), pqwInternal(0, SLHDSAContext(), m))
		mp := pqwInternal(0, ctx, m)
		add("neg-mldsa87-prefix-twice", "the wallet built M' = 0x00 || 0x11 || ctx || M itself and passed it to the external interface with ctx", mp, ctx, pqwInternal(0, ctx, mp))
		hh := append(bytes.Clone(hmd), htx...)
		add("neg-mldsa87-no-outer-sha256", "signed H_md || H_tx (64 bytes) instead of M = SHA-256(H_md || H_tx)", hh, ctx, pqwInternal(0, ctx, hh))
		ph := sha256.Sum256(m)
		rep := append(pqwPrehashOID(), ph[:]...)
		add("neg-mldsa87-prehash-representative", "signed the HashML-DSA representative OID(SHA-256) || SHA-256(M) as a pure message", rep, ctx, pqwInternal(0, ctx, rep))

		// HashML-DSA proper: the pinned library has no HashML-DSA signer, so
		// the vector gives the internal message only
		out = append(out, pqwNegativeSigning{
			ID: "neg-mldsa87-hashmldsa", Algorithm: "ML-DSA-87", BaseVector: base,
			Mistake:         "HashML-DSA (FIPS 204 Algorithm 4) with SHA-256 over M. The internal message starts with 0x01; the protocol requires 0x00 (pure ML-DSA).",
			SignedMessage:   hex.EncodeToString(m),
			SignedContext:   pqwStr(string(ctx)),
			PreHash:         "SHA-256",
			InternalMessage: hex.EncodeToString(pqwInternal(1, ctx, rep)),
			Expected: pqwExpected{
				VerifiesUnderProtocol: pqwBool(false),
				StructuralCheck:       "pass",
				Status:                errors.Unauthenticated.String(),
				Code:                  uint64(errors.Unauthenticated),
				Error:                 "invalid signature",
				Client:                "No signature is given: the generator's library has no HashML-DSA signer. If the library builds this internal message (first byte 0x01), it is the wrong mode; compare with internalMessage of mldsa87-vectors.json (field message), which starts with 0x00.",
			},
		})

		// Wrong lengths
		mutate := func(id, mutation string, f func(s *MLDSA87Signature)) {
			s := sig.(*MLDSA87Signature).Copy()
			s.PublicKey = bytes.Clone(s.PublicKey)
			s.Signature = bytes.Clone(s.Signature)
			f(s)
			b, err := s.MarshalBinary()
			require.NoError(t, err)
			d, err := UnmarshalSignature(b)
			require.NoError(t, err)
			err = CheckUserSignatureStructure(d)
			require.Error(t, err)
			require.Equal(t, errors.BadRequest, errors.Code(err))
			h := sha256.Sum256(b)
			out = append(out, pqwNegativeSigning{
				ID: id, Algorithm: "ML-DSA-87", BaseVector: base, Mistake: "wrong field length",
				Mutation:              mutation,
				SignatureBinaryLength: len(b),
				SignatureBinarySha256: hex.EncodeToString(h[:]),
				Expected: pqwExpected{
					StructuralCheck: "fail",
					Status:          errors.BadRequest.String(),
					Code:            uint64(errors.BadRequest),
					Error:           err.Error(),
					Client:          pqwClientLength,
				},
			})
		}
		mutate("neg-mldsa87-publickey-2591", "publicKey = publicKey[0:2591] (last byte removed); re-encode", func(s *MLDSA87Signature) { s.PublicKey = s.PublicKey[:2591] })
		mutate("neg-mldsa87-publickey-2593", "publicKey = publicKey || 0x00; re-encode", func(s *MLDSA87Signature) { s.PublicKey = append(s.PublicKey, 0) })
		mutate("neg-mldsa87-signature-4626", "signature = signature[0:4626] (last byte removed); re-encode", func(s *MLDSA87Signature) { s.Signature = s.Signature[:4626] })
		mutate("neg-mldsa87-signature-4628", "signature = signature || 0x00; re-encode", func(s *MLDSA87Signature) { s.Signature = append(s.Signature, 0) })

		// Initiator
		_, err := sig.(*MLDSA87Signature).Initiator()
		require.ErrorIs(t, err, ErrCannotInitiate)
		out = append(out, pqwNegativeSigning{
			ID: "neg-mldsa87-merkle-initiator", Algorithm: "ML-DSA-87", BaseVector: base,
			Mistake: "the wallet asked for a Merkle initiator hash (the legacy Ed25519 default)",
			Expected: pqwExpected{
				MerkleInitiator: "not defined",
				Client:          "The wallet MUST refuse the request before signing (reference client error: \"mldsa87 signatures cannot initiate with a Merkle hash\") and use the plain initiator: header Initiator = H_md.",
			},
		})

		initiatorCase := func(id, mistake string, initiator [32]byte, status errors.Status, msg, client string) {
			tx := new(Transaction)
			b, err := txn.MarshalBinary()
			require.NoError(t, err)
			require.NoError(t, tx.UnmarshalBinary(b))
			tx.Header.Initiator = initiator
			tb, err := tx.MarshalBinary()
			require.NoError(t, err)
			require.NoError(t, tx.UnmarshalBinary(tb))
			h := tx.GetHash()
			mm := sha256.Sum256(append(bytes.Clone(hmd), h...))
			raw := sign(mm[:], ctx)
			s := pqwWithSignature(sig, raw).(*MLDSA87Signature)
			s.TransactionHash = *(*[32]byte)(h)
			require.True(t, VerifyUserSignature(s, tx))
			did, _ := SignatureDidInitiate(s, tx.Header.Initiator[:], nil)
			require.False(t, did)
			e := pqwExpected{
				VerifiesUnderProtocol: pqwBool(true),
				StructuralCheck:       "pass",
				Initiates:             pqwBool(false),
				Error:                 msg,
				Client:                client,
			}
			if status != 0 {
				e.Status = status.String()
				e.Code = uint64(status)
			}
			out = append(out, pqwNegativeSigning{
				ID: id, Algorithm: "ML-DSA-87", BaseVector: base, Mistake: mistake,
				Transaction:     hex.EncodeToString(tb),
				MetadataHash:    hex.EncodeToString(hmd),
				TransactionHash: hex.EncodeToString(h),
				SignedMessage:   hex.EncodeToString(mm[:]),
				SignedContext:   pqwStr(string(ctx)),
				Signature:       hex.EncodeToString(raw),
				Expected:        e,
			})
		}
		initiatorCase("neg-mldsa87-initiator-unset", "H_tx computed with the header Initiator left zero", [32]byte{}, errors.BadRequest, "missing initiator",
			"The signature verifies against this transaction, but a user transaction with a zero Initiator is rejected. The wallet MUST set Initiator = H_md before computing H_tx.")
		nokey := sig.(*MLDSA87Signature).Copy()
		nokey.PublicKey = nil
		initiatorCase("neg-mldsa87-initiator-without-publickey", "Initiator computed from metadata without the PublicKey field", *(*[32]byte)(nokey.Metadata().Hash()), 0, "",
			"The signature verifies, but it does not initiate the transaction (Initiator != H_md of the submitted signature), so the transaction has no initiator. The wallet MUST compute H_md over the complete metadata, PublicKey included.")
	}

	// SLH-DSA-SHAKE-256s
	{
		const base = "slhdsa-shake256s-vectors.json#undelegated"
		sig, txn, hmd, htx, m := pqwBase(t, slhdsaVectorsFile)
		seeds := make([]byte, 96)
		for i := range seeds {
			seeds[i] = byte(i)
		}
		skb, err := SLHDSAShake256sKeyFromSeeds(seeds)
		require.NoError(t, err)
		sk := &slhdsa.PrivateKey{ID: slhdsa.SHAKE_256s}
		require.NoError(t, sk.UnmarshalBinary(skb))
		pk := sk.PublicKey()
		ctx := SLHDSAContext()
		add := func(id, mistake string, msg, c []byte, prehash bool, internal []byte) {
			var mm *slhdsa.Message
			if prehash {
				ph, err := slhdsa.NewPreHashWithHash(crypto.SHA256)
				require.NoError(t, err)
				_, _ = ph.Write(msg)
				mm, err = ph.BuildMessage()
				require.NoError(t, err)
			} else {
				mm = slhdsa.NewMessage(msg)
			}
			raw, err := slhdsa.SignDeterministic(sk, mm, c)
			require.NoError(t, err)
			require.True(t, slhdsa.Verify(&pk, mm, raw, c))
			n := pqwNegativeSigning{
				ID: id, Algorithm: "SLH-DSA-SHAKE-256s", Mistake: mistake, BaseVector: base,
				SignedMessage: hex.EncodeToString(msg), SignedContext: pqwStr(string(c)),
				InternalMessage: hex.EncodeToString(internal),
				Signature:       hex.EncodeToString(raw),
				Expected:        cryptoFail(pqwWithSignature(sig, raw), txn),
			}
			if prehash {
				n.PreHash = "SHA-256"
			}
			out = append(out, n)
		}
		add("neg-slhdsa-empty-context", "pure SLH-DSA over M with the empty context", m, nil, false, pqwInternal(0, nil, m))
		add("neg-slhdsa-mldsa-context", "pure SLH-DSA over M with the ML-DSA-87 context accumulate/sig/v1", m, MLDSA87Context(), false, pqwInternal(0, MLDSA87Context(), m))
		v2 := []byte("accumulate/sig/slhdsa/v2")
		add("neg-slhdsa-wrong-context", "pure SLH-DSA over M with context accumulate/sig/slhdsa/v2", m, v2, false, pqwInternal(0, v2, m))
		ph := sha256.Sum256(m)
		add("neg-slhdsa-hashslhdsa", "HashSLH-DSA (FIPS 205 Algorithm 23) with SHA-256 over M", m, ctx, true, pqwInternal(1, ctx, append(pqwPrehashOID(), ph[:]...)))
		mp := pqwInternal(0, ctx, m)
		add("neg-slhdsa-prefix-twice", "the wallet built M' = 0x00 || 0x18 || ctx || M itself and passed it to the external interface with ctx", mp, ctx, false, pqwInternal(0, ctx, mp))
		hh := append(bytes.Clone(hmd), htx...)
		add("neg-slhdsa-no-outer-sha256", "signed H_md || H_tx (64 bytes) instead of M = SHA-256(H_md || H_tx)", hh, ctx, false, pqwInternal(0, ctx, hh))

		mutate := func(id, mutation string, f func(s *SLHDSAShake256sSignature)) {
			s := sig.(*SLHDSAShake256sSignature).Copy()
			s.PublicKey = bytes.Clone(s.PublicKey)
			s.Signature = bytes.Clone(s.Signature)
			f(s)
			b, err := s.MarshalBinary()
			require.NoError(t, err)
			d, err := UnmarshalSignature(b)
			require.NoError(t, err)
			err = CheckUserSignatureStructure(d)
			require.Error(t, err)
			require.Equal(t, errors.BadRequest, errors.Code(err))
			h := sha256.Sum256(b)
			out = append(out, pqwNegativeSigning{
				ID: id, Algorithm: "SLH-DSA-SHAKE-256s", BaseVector: base, Mistake: "wrong field length",
				Mutation:              mutation,
				SignatureBinaryLength: len(b),
				SignatureBinarySha256: hex.EncodeToString(h[:]),
				Expected: pqwExpected{
					StructuralCheck: "fail",
					Status:          errors.BadRequest.String(),
					Code:            uint64(errors.BadRequest),
					Error:           err.Error(),
					Client:          pqwClientLength,
				},
			})
		}
		mutate("neg-slhdsa-publickey-63", "publicKey = publicKey[0:63] (last byte removed); re-encode", func(s *SLHDSAShake256sSignature) { s.PublicKey = s.PublicKey[:63] })
		mutate("neg-slhdsa-publickey-65", "publicKey = publicKey || 0x00; re-encode", func(s *SLHDSAShake256sSignature) { s.PublicKey = append(s.PublicKey, 0) })
		mutate("neg-slhdsa-signature-29791", "signature = signature[0:29791] (last byte removed); re-encode", func(s *SLHDSAShake256sSignature) { s.Signature = s.Signature[:29791] })
		mutate("neg-slhdsa-signature-29793", "signature = signature || 0x00; re-encode", func(s *SLHDSAShake256sSignature) { s.Signature = append(s.Signature, 0) })

		_, err = sig.(*SLHDSAShake256sSignature).Initiator()
		require.ErrorIs(t, err, ErrCannotInitiate)
		out = append(out, pqwNegativeSigning{
			ID: "neg-slhdsa-merkle-initiator", Algorithm: "SLH-DSA-SHAKE-256s", BaseVector: base,
			Mistake: "the wallet asked for a Merkle initiator hash (the legacy Ed25519 default)",
			Expected: pqwExpected{
				MerkleInitiator: "not defined",
				Client:          "The wallet MUST refuse the request before signing (reference client error: \"slhdsaShake256s signatures cannot initiate with a Merkle hash\") and use the plain initiator: header Initiator = H_md.",
			},
		})
	}
	return out
}

// ---- Encodings ----

func pqwEncode(t testing.TB, id, desc, kind string, v interface {
	MarshalBinary() ([]byte, error)
}, decode func([]byte) (any, error), expected string) pqwEncoding {
	b, err := v.MarshalBinary()
	require.NoError(t, err)
	j, err := json.Marshal(v)
	require.NoError(t, err)

	// Binary round trip
	d, err := decode(b)
	require.NoError(t, err)
	b2, err := d.(interface{ MarshalBinary() ([]byte, error) }).MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, b, b2, id)
	j2, err := json.Marshal(d)
	require.NoError(t, err)
	require.JSONEq(t, string(j), string(j2), id)

	h := sha256.Sum256(b)
	return pqwEncoding{ID: id, Description: desc, Kind: kind, Binary: hex.EncodeToString(b), BinarySha256: hex.EncodeToString(h[:]), JSON: j, Expected: expected}
}

func pqwBuildEncodings(t testing.TB, keyText []pqwKeyText, derive []pqwDerivation) []pqwEncoding {
	var mlHash, slHash, edHash []byte
	for _, k := range keyText {
		switch k.ID {
		case "keytext-mldsa87-0":
			mlHash = pqwUnhex(t, k.KeyHash)
		case "keytext-slhdsa-0":
			slHash = pqwUnhex(t, k.KeyHash)
		}
	}
	for _, d := range derive {
		if d.ID == "derive-ed25519-0" {
			edHash = pqwUnhex(t, d.KeyHash)
		}
	}
	require.NotNil(t, mlHash)
	require.NotNil(t, slHash)
	require.NotNil(t, edHash)

	body := func(b []byte) (any, error) { return UnmarshalTransactionBody(b) }
	op := func(b []byte) (any, error) { return UnmarshalKeyPageOperation(b) }
	acct := func(b []byte) (any, error) { return UnmarshalAccount(b) }
	both := []SignatureFamily{SignatureFamilyMLDSA, SignatureFamilySLHDSA}
	policy := &SetSignaturePolicyKeyPageOperation{Accepted: both, Required: both}

	unordered := &SetSignaturePolicyKeyPageOperation{Accepted: []SignatureFamily{SignatureFamilySLHDSA, SignatureFamilyMLDSA}}
	uerr := CheckSignatureFamilySet(unordered.Accepted)
	require.Error(t, uerr)

	book := &KeyBook{
		Url:              AccountUrl("alice", "book"),
		BookType:         BookTypeNormal,
		AccountAuth:      AccountAuth{Authorities: []AuthorityEntry{{Url: AccountUrl("alice", "book")}}},
		PageCount:        1,
		AcceptedFamilies: both,
		RequiredFamilies: both,
	}

	return []pqwEncoding{
		pqwEncode(t, "enc-update-key-page-add-mldsa87", "UpdateKeyPage body: AddKey with the key hash of keytext-mldsa87-0", "transactionBody",
			&UpdateKeyPage{Operation: []KeyPageOperation{&AddKeyOperation{Entry: KeySpecParams{KeyHash: mlHash}}}}, body, ""),
		pqwEncode(t, "enc-update-key-page-add-slhdsa", "UpdateKeyPage body: AddKey with the key hash of keytext-slhdsa-0", "transactionBody",
			&UpdateKeyPage{Operation: []KeyPageOperation{&AddKeyOperation{Entry: KeySpecParams{KeyHash: slHash}}}}, body, ""),
		pqwEncode(t, "enc-set-signature-policy-op", "SetSignaturePolicy operation alone, accepted and required {mldsa, slhdsa}", "keyPageOperation",
			policy, op, ""),
		pqwEncode(t, "enc-update-key-page-set-policy", "UpdateKeyPage body: SetSignaturePolicy accepted {mldsa, slhdsa}, required {mldsa, slhdsa}; principal must be page 1", "transactionBody",
			&UpdateKeyPage{Operation: []KeyPageOperation{policy}}, body, ""),
		pqwEncode(t, "enc-update-key-page-migrate", "UpdateKeyPage body, AIP-058 example 1 step 2: SetSignaturePolicy accepted {mldsa} then RemoveKey of the Ed25519 key hash of derive-ed25519-0; signed by the ML-DSA-87 key", "transactionBody",
			&UpdateKeyPage{Operation: []KeyPageOperation{
				&SetSignaturePolicyKeyPageOperation{Accepted: []SignatureFamily{SignatureFamilyMLDSA}},
				&RemoveKeyOperation{Entry: KeySpecParams{KeyHash: edHash}},
			}}, body, ""),
		pqwEncode(t, "enc-keybook-policy", "KeyBook acc://alice.acme/book with accepted and required {mldsa, slhdsa}", "account",
			book, acct, ""),
		pqwEncode(t, "enc-set-signature-policy-unordered", "SetSignaturePolicy with accepted {slhdsa, mldsa} (not ascending): decodes and re-encodes byte for byte, and the transaction fails", "keyPageOperation",
			unordered, op, errors.BadRequest.String()+": "+uerr.Error()),
	}
}

// ---- Constants ----

func pqwBuildConstants() pqwConstants {
	nv := func(name string, v uint64) pqwNamedValue { return pqwNamedValue{name, v} }
	c := pqwConstants{
		ID: "constants",
		SignatureTypes: []pqwNamedValue{
			nv(SignatureTypeED25519.String(), SignatureTypeED25519.GetEnumValue()),
			nv(SignatureTypeDelegated.String(), SignatureTypeDelegated.GetEnumValue()),
			nv(SignatureTypeMLDSA87.String(), SignatureTypeMLDSA87.GetEnumValue()),
			nv(SignatureTypeSLHDSAShake256s.String(), SignatureTypeSLHDSAShake256s.GetEnumValue()),
		},
		KeyPageOperations: []pqwNamedValue{
			nv(KeyPageOperationTypeAdd.String(), KeyPageOperationTypeAdd.GetEnumValue()),
			nv(KeyPageOperationTypeRemove.String(), KeyPageOperationTypeRemove.GetEnumValue()),
			nv(KeyPageOperationTypeUpdate.String(), KeyPageOperationTypeUpdate.GetEnumValue()),
			nv(KeyPageOperationTypeSetSignaturePolicy.String(), KeyPageOperationTypeSetSignaturePolicy.GetEnumValue()),
		},
		MLDSA87Context:       string(MLDSA87Context()),
		MLDSA87ContextHex:    hex.EncodeToString(MLDSA87Context()),
		SLHDSAContext:        string(SLHDSAContext()),
		SLHDSAContextHex:     hex.EncodeToString(SLHDSAContext()),
		MLDSA87PublicKeySize: MLDSA87PublicKeySize,
		MLDSA87SignatureSize: MLDSA87SignatureSize,
		MLDSA87SeedSize:      MLDSA87SeedSize,
		SLHDSAPublicKeySize:  SLHDSAShake256sPublicKeySize,
		SLHDSASignatureSize:  SLHDSAShake256sSignatureSize,
		SLHDSAPrivateKeySize: SLHDSAShake256sPrivateKeySize,
		FixedSizeMLDSA87:     SignatureFixedSize(SignatureTypeMLDSA87),
		FixedSizeSLHDSA:      SignatureFixedSize(SignatureTypeSLHDSAShake256s),
		SignatureSizeMax:     SignatureSizeMax,
		DelegationDepthLimit: DelegationDepthLimit,
		TransactionSizeMax:   TransactionSizeMax,
		FeeSignatureUnits:    uint64(FeeSignature),
		FeeUnitsPerCredit:    uint64(CreditPrecision),
	}
	for f := SignatureFamilyUnknown; f <= SignatureFamilySLHDSA; f++ {
		c.SignatureFamilies = append(c.SignatureFamilies, nv(f.String(), uint64(f)))
	}
	for v := ExecutorVersionV2Kourou; v <= ExecutorVersionV2Wallops; v++ {
		c.ExecutorVersions = append(c.ExecutorVersions, nv(v.String(), uint64(v)))
	}
	return c
}

func pqwBuild(t testing.TB) *pqwVectors {
	derive := pqwBuildDerivation(t)
	keyText := pqwBuildKeyText(t)
	h := pqwFeeTxnHash()
	return &pqwVectors{
		Comment:   "Wallet developer vectors for ML-DSA-87 (AIP-057), signature-type policy (AIP-058) and SLH-DSA-SHAKE-256s (AIP-061). See docs/developer/post-quantum-wallets.md. Bytes are lowercase hex unless a field says otherwise.",
		Constants: pqwBuildConstants(),
		FeeTemplate: pqwFeeTemplate{
			Note:            "Every fee row builds its innermost key signature from these fields; publicKey and signature are filled with keyAndSignatureFill to their exact lengths (Ed25519: 32 and 64 bytes), memo with memoLength copies of memoFill (ASCII) and data with dataLength copies of dataFill. Delegators are applied inner first. Signatures need not verify: S, V, chunks and fee depend only on the encoding.",
			Signer:          "acc://alice.acme/book/1",
			SignerVersion:   1,
			Timestamp:       pqwFeeTimestamp,
			TransactionHash: hex.EncodeToString(h[:]),
			KeyAndSigFill:   "00",
			MemoFill:        "a",
			DataFill:        "64",
		},
		Derivation:      derive,
		KeyText:         keyText,
		Fees:            pqwBuildFees(t),
		FeeExamples:     pqwBuildFeeExamples(t),
		NegativeSigning: pqwBuildNegative(t),
		Encodings:       pqwBuildEncodings(t, keyText, derive),
	}
}

// pqwWalletReference are the outputs of the reference wallet
// (gitlab.com/accumulatenetwork/core/wallet, cmd/accumulate/walletd/bip44 and
// address.FromPrivateKeyBytes) for the same mnemonics and paths. The wallet is
// a separate module, so its outputs are copied here.
var pqwWalletReference = map[string][5]string{
	// id: private key (xi or seed), key hash, public key text, private key text, lite identity
	"derive-mldsa87-aip057-0":     {"c91baec4182e6cec3dd3874550b1e05d3327e7f5cca1b850e3c2a1ec1ea7fd07", "42318ae5f906f3b54e12263685f6481ccf99a5e3b06b615c62af6976c0bc6d92", "AC4W9pqXwdqu2cjNKjiVbZRv8GZP9gu2gzEqfAqAGxmqVW2VcYpL", "AS42Xa3Aq8qmWKbQtAUtjvF3WcC81tVyom4v2e7UZJgPJGa3tyHKq", "acc://42318ae5f906f3b54e12263685f6481ccf99a5e33eb5856f"},
	"derive-mldsa87-aip057-1":     {"5c04aa8db7e10c0cdf4a7b755e23d32d20f3f04901a64008d7afed4831cfbb76", "7a59962cb70d87fd18fed19259adb32c38b89c3f3d5a10c749e6406005278b5b", "AC4vtGP9TPNtuvitwXS6JcgSwuzqx8CSVPiiu7cJTh2V4xc9iecJ", "AS4hXUxr6emqw5oQcTgw5K1BNjZYVZCXtEDCzKCKSNttJ5VmWA1z", "acc://7a59962cb70d87fd18fed19259adb32c38b89c3ff0eb9e3f"},
	"derive-mldsa87-aip057-2":     {"8e4b689c094fe17aeae4ba13b7698dc3e5664ea9abfeb1d3233e46ecf329498f", "81cfd982069cf0c5066381859020f18e0a257b054de7f7060aae4e323a64148d", "AC4zAsXKiEeW3F5ZoFv51HMyEnTefmfk9oXd5otmzkAb4DcWFMnZ", "AS425fiyU9HLGhf2R8WxAmHKkzhTfqN8qDdrMBUsaBsjQPpHcwHmZ", "acc://81cfd982069cf0c5066381859020f18e0a257b05c28b52e8"},
	"derive-mldsa87-12word-0":     {"c89b5f1da6292f7d25e510f82c95738f58789ba6a073aba1f4a64ba1b513d4af", "e31bb2626c41cdc6cc672e45be35028bc82b24ecc36d58a95b2d5d38217a568c", "AC42j2B64nV3eMPKtF6k5boG1gK84RLEUxZddgGfHD4dC8tmuwVVw", "AS42XMEbxpf9ht94TBtuxjm6rccYgfPayDfsrXEXyqgorEhjHLRue", "acc://e31bb2626c41cdc6cc672e45be35028bc82b24ec9914e967"},
	"derive-mldsa87-passphrase-0": {"55a10999b7f07dd0cbe41b4379ffb96a2929656ff19534ee470c116c49cf7195", "d9b2fac36e908e8e12ebb0986b42f69dd81e2b285294038e9eaa80b0386d0e3d", "AC42esqGvMvXCWp2QASP4bFMWHtMD26xXSLCd2W81jLZU6RRJn1gW", "AS4eiHCKLC1zoxZaejKZPbR5dyfupL1R29kud5vetbHXjyspessQ", "acc://d9b2fac36e908e8e12ebb0986b42f69dd81e2b28bf0fe752"},
	"derive-ed25519-0":            {"28224d6c8860627997c460ab55c565ca4f79cf7a521a1f9c59b4b29844496454", "081a2c120834760ccf108bb296b4559bf4cef22023d3da50715323a0270d1d47", "AC14ZxirZVNGD231e9EU4eVjbFbMYrB7gg1ZW9Whj4MedYPQmWRT", "AS1JgAoYbbjmRi22gSuDvxwgXAk3ACYKcwoxvaUuvUEbh3GfXbd7", "acc://081a2c120834760ccf108bb296b4559bf4cef220bb106b45"},
	"derive-ed25519-1":            {"80772ceb3dae24fbfcca4ee01fef116b2d08e8b600685db7b75bd7468c00e674", "48453c36e97efbf532c53d003d89d46c891e99b51b5870caa2f719576cd370b8", "AC1Yq3zkQUhLeekqnu6iSLq7sdaik3dBWX6VB9t8EMCmk4s6FU3L", "AS1yaUp7mJ43F24P6Mvj69odLopo4rR9f652ahfuEqnyzcUefTST", "acc://48453c36e97efbf532c53d003d89d46c891e99b59b36f984"},
	"derive-eth-0":                {"1ab42cc412b618bdea3a599e3c9bae199ebf030895b039e9db1e30dafb12b727", "9858effd232b4033e47d90003d41ec34ecaeda94", "0x9858effd232b4033e47d90003d41ec34ecaeda94", "1ab42cc412b618bdea3a599e3c9bae199ebf030895b039e9db1e30dafb12b727", "acc://9858effd232b4033e47d90003d41ec34ecaeda9470621dab"},
	"derive-btc-0":                {"e284129cc0922579a535bbf4d1a3b25773090d28c909bc0fed73b5e0222cc372", "d986ed01b7a22225a70edbf2ba7cfb63a15cb3aa", "BT1LqBGSKuX5yYUonjxT5qGfpUsXKYYWeabA", "L4p2b9VAf8k5aUahF1JCJUzZkgNEAqLfq8DDdQiyAprQAKSbu8hf", "acc://d986ed01b7a22225a70edbf2ba7cfb63a15cb3aa96adf275"},
	"derive-rcd1-0":               {"06713f19fa6df0351f8d502f7cffb80ca3b9c3e0849746ee06c1a993c5287b4c", "89706af417c17aad87500edd445186eefa2a6c9ac36d30eac07c47f59c1a8666", "FA31cFmXPH6SbLwMAMMynuRWArQdSv7wVxGLTb3i9NnkJnKesadN", "Fs1NLsSHKAHe25ZSZG94ww2LPPsshQ8BwECB1Xtz8n8R7Qa1kMCF", "acc://89706af417c17aad87500edd445186eefa2a6c9a4a86f55d"},
}

func TestPQWalletDerivation(t *testing.T) {
	// BIP-39 reference seeds (the TREZOR vectors and the wallet's test)
	require.Equal(t, "5eb00bbddcf069084889a8ab9155568165f5c453ccb85e70811aaed6f6da5fc19a5ac40b389cd370d086206dec8aa6c43daea6690f20ad3d8d48b2d2ce9e38e4",
		hex.EncodeToString(pqwBIP39Seed(t, pqwMnemonicAIP057, "")))
	require.Equal(t, "bda85446c68413707090a52022edd26a1c9462295029f2e60cd7c4f2bbd3097170af7a4d73245cafa9c3cca8d561a7c3de6f5d4a10be8ed2a5e608d68f92fcc8",
		hex.EncodeToString(pqwBIP39Seed(t, pqwMnemonic24, "TREZOR")))

	derive := pqwBuildDerivation(t)

	// The AIP-057 text vector (Test cases, Wallet derivation)
	d := derive[0]
	require.Equal(t, "derive-mldsa87-aip057-0", d.ID)
	require.Equal(t, "fcf79cbc0c201036bb7f11f21545d04dd5d3693bf77aa7972245dea6c29973a5", d.MasterK)
	require.Equal(t, "4a173b001e47c6733040f2960194795a986aab7d1339736d9a1d601e0ff188f3", d.MasterC)
	require.Equal(t, "c91baec4182e6cec3dd3874550b1e05d3327e7f5cca1b850e3c2a1ec1ea7fd07", d.PrivateKey)
	require.Equal(t, "42318ae5f906f3b54e12263685f6481ccf99a5e3b06b615c62af6976c0bc6d92", d.KeyHash)
	require.Equal(t, "acc://42318ae5f906f3b54e12263685f6481ccf99a5e33eb5856f", d.LiteIdentity)

	// The reference wallet
	require.Len(t, derive, len(pqwWalletReference))
	for _, d := range derive {
		w, ok := pqwWalletReference[d.ID]
		require.True(t, ok, d.ID)
		require.Equal(t, w, [5]string{d.PrivateKey, d.KeyHash, d.PublicKeyText, d.PrivateKeyText, d.LiteIdentity}, d.ID)
	}

	// The ML-DSA-87 tree refuses a non-hardened level
	require.Panics(t, func() {
		pqwDeriveHardenedOnly(&pqwPanicT{t}, "ML-DSA-87 seed", make([]byte, 64), pqwParsePath(t, "m/44'/281'/0'/0'/0"))
	})
}

// pqwPanicT turns a require failure into a panic, to test that a helper
// refuses an input.
type pqwPanicT struct{ testing.TB }

func (p *pqwPanicT) Errorf(format string, args ...any) { panic(fmt.Sprintf(format, args...)) }
func (p *pqwPanicT) FailNow()                          { panic("fail") }

// TestPQWalletVectors regenerates the wallet developer vectors and compares
// them with the published file.
func TestPQWalletVectors(t *testing.T) {
	got := pqwBuild(t)
	b, err := json.MarshalIndent(got, "", "  ")
	require.NoError(t, err)
	b = append(b, '\n')

	if os.Getenv("PQ_WALLET_VECTORS_UPDATE") == "1" {
		require.NoError(t, os.WriteFile(pqWalletVectorsFile, b, 0644))
		return
	}

	want, err := os.ReadFile(pqWalletVectorsFile)
	require.NoError(t, err)
	if !bytes.Equal(want, b) {
		var w pqwVectors
		require.NoError(t, json.Unmarshal(want, &w))
		require.Equal(t, &w, got)
		t.Fatal("the vectors file differs in formatting only")
	}

	// Every ID is unique and ASCII only
	var v pqwVectors
	require.NoError(t, json.Unmarshal(want, &v))
	ids := map[string]bool{v.Constants.ID: true}
	add := func(id string) {
		require.NotEmpty(t, id)
		require.False(t, ids[id], "duplicate id %s", id)
		ids[id] = true
	}
	for _, x := range v.Derivation {
		add(x.ID)
	}
	for _, x := range v.KeyText {
		add(x.ID)
	}
	for _, x := range v.Fees {
		add(x.ID)
	}
	for _, x := range v.FeeExamples {
		add(x.ID)
	}
	for _, x := range v.NegativeSigning {
		add(x.ID)
	}
	for _, x := range v.Encodings {
		add(x.ID)
	}
	for _, c := range want {
		require.Less(t, c, byte(0x80), "the vectors file must be ASCII")
	}
}
