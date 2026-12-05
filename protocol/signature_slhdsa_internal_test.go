// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
)

func slhdsaInternalTestKey(t testing.TB) []byte {
	seeds := sha256.Sum256([]byte(t.Name()))
	all := append(append(append([]byte{}, seeds[:]...), seeds[:]...), seeds[:]...)
	all[32] ^= 1
	all[64] ^= 2
	sk, err := SLHDSAShake256sKeyFromSeeds(all)
	require.NoError(t, err)
	return sk
}

func slhdsaInternalTestSig(t testing.TB, sk []byte) *SLHDSAShake256sSignature {
	pk, err := SLHDSAShake256sPublicKey(sk)
	require.NoError(t, err)
	return &SLHDSAShake256sSignature{PublicKey: pk, Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// TestSLHDSAFaultHooks checks the hedged signing path of AIP-061 section 6
// with faulty randomness and faulty backends: no signature is released unless
// 32 random bytes were read in full and the backend output has the exact
// length and verifies.
func TestSLHDSAFaultHooks(t *testing.T) {
	sk := slhdsaInternalTestKey(t)
	txnHash := sha256.Sum256([]byte("txn"))

	// A backend that must not be called
	never := func(*slhdsa.PrivateKey, io.Reader, []byte, []byte) ([]byte, error) {
		t.Fatal("the backend was called")
		return nil, nil
	}

	t.Run("Short read", func(t *testing.T) {
		sig := slhdsaInternalTestSig(t, sk)
		err := signSLHDSAShake256s(sig, sk, nil, txnHash[:], io.LimitReader(rand.Reader, 31), never)
		require.Error(t, err)
		require.Nil(t, sig.Signature)
	})

	t.Run("Read error", func(t *testing.T) {
		sig := slhdsaInternalTestSig(t, sk)
		err := signSLHDSAShake256s(sig, sk, nil, txnHash[:], errReader{errors.New("entropy source failed")}, never)
		require.ErrorContains(t, err, "entropy source failed")
		require.Nil(t, sig.Signature)
	})

	t.Run("Empty reader", func(t *testing.T) {
		sig := slhdsaInternalTestSig(t, sk)
		err := signSLHDSAShake256s(sig, sk, nil, txnHash[:], bytes.NewReader(nil), never)
		require.Error(t, err)
		require.Nil(t, sig.Signature)
	})

	// One signature made through the production backend from a reader that
	// returns one byte per call: the 32 bytes are read in full, passed to
	// the backend unchanged, and the result equals CIRCL's randomized
	// signature with the same addrnd.
	addrnd := bytes.Repeat([]byte{0x5a}, 32)
	addrnd[31] = 0xa5
	var good []byte
	t.Run("Full read", func(t *testing.T) {
		var gotRnd, gotMsg, gotCtx []byte
		recording := func(k *slhdsa.PrivateKey, r io.Reader, msg, ctx []byte) ([]byte, error) {
			b, err := io.ReadAll(r)
			require.NoError(t, err)
			gotRnd, gotMsg, gotCtx = b, msg, ctx
			return circlSLHDSASign(k, bytes.NewReader(b), msg, ctx)
		}
		sig := slhdsaInternalTestSig(t, sk)
		require.NoError(t, signSLHDSAShake256s(sig, sk, nil, txnHash[:], iotest.OneByteReader(bytes.NewReader(addrnd)), recording))
		require.Equal(t, addrnd, gotRnd)
		require.Equal(t, []byte("accumulate/sig/slhdsa/v1"), gotCtx)
		m := sha256.Sum256(append(sig.Metadata().Hash(), txnHash[:]...))
		require.Equal(t, m[:], gotMsg)
		require.Len(t, sig.Signature, SLHDSAShake256sSignatureSize)
		require.True(t, VerifySLHDSAShake256sHash(sig.PublicKey, m[:], sig.Signature))

		key, err := parseSLHDSAShake256sPrivateKey(sk)
		require.NoError(t, err)
		want, err := slhdsa.SignRandomized(key, bytes.NewReader(addrnd), slhdsa.NewMessage(m[:]), SLHDSAContext())
		require.NoError(t, err)
		require.Equal(t, want, sig.Signature)
		good = sig.Signature
	})
	require.NotNil(t, good)

	for name, out := range map[string][]byte{
		"Empty output":       {},
		"Short output":       good[:SLHDSAShake256sSignatureSize-1],
		"Long output":        append(append([]byte{}, good...), 0),
		"Unverifiable":       append([]byte{good[0] ^ 1}, good[1:]...),
		"Zero signature":     make([]byte, SLHDSAShake256sSignatureSize),
		"Truncated to 4,627": good[:MLDSA87SignatureSize],
	} {
		t.Run(name, func(t *testing.T) {
			backend := func(*slhdsa.PrivateKey, io.Reader, []byte, []byte) ([]byte, error) { return out, nil }
			sig := slhdsaInternalTestSig(t, sk)
			err := signSLHDSAShake256s(sig, sk, nil, txnHash[:], bytes.NewReader(addrnd), backend)
			require.Error(t, err)
			require.Nil(t, sig.Signature, "the signature was released")
		})
	}

	t.Run("Backend error", func(t *testing.T) {
		backend := func(*slhdsa.PrivateKey, io.Reader, []byte, []byte) ([]byte, error) {
			return good, errors.New("backend failed")
		}
		sig := slhdsaInternalTestSig(t, sk)
		err := signSLHDSAShake256s(sig, sk, nil, txnHash[:], bytes.NewReader(addrnd), backend)
		require.ErrorContains(t, err, "backend failed")
		require.Nil(t, sig.Signature)
	})

	t.Run("Signature for another message", func(t *testing.T) {
		// The backend's output is a valid signature, but of the transaction
		// hash rather than of M
		key, err := parseSLHDSAShake256sPrivateKey(sk)
		require.NoError(t, err)
		other, err := slhdsa.SignRandomized(key, bytes.NewReader(addrnd), slhdsa.NewMessage(txnHash[:]), SLHDSAContext())
		require.NoError(t, err)
		backend := func(*slhdsa.PrivateKey, io.Reader, []byte, []byte) ([]byte, error) { return other, nil }
		sig := slhdsaInternalTestSig(t, sk)
		require.Error(t, signSLHDSAShake256s(sig, sk, nil, txnHash[:], bytes.NewReader(addrnd), backend))
		require.Nil(t, sig.Signature)
	})
}

// TestSLHDSAEntryPoints checks that no production file that uses CIRCL's
// SLH-DSA calls a deterministic, pre-hash or empty-context entry point, and
// that SignSLHDSAShake256s reads addrnd from crypto/rand (AIP-061,
// Implementation).
func TestSLHDSAEntryPoints(t *testing.T) {
	root, err := filepath.Abs("..")
	require.NoError(t, err)
	var users []string
	modCache := os.Getenv("GOMODCACHE")
	if modCache == "" {
		if gp := filepath.SplitList(os.Getenv("GOPATH")); len(gp) > 0 {
			modCache = filepath.Join(gp[0], "pkg", "mod")
		}
	}
	if modCache != "" {
		modCache, _ = filepath.Abs(modCache)
	}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "tools", "vendor":
				return filepath.SkipDir
			}
			// Only this module's own source: skip the module cache wherever
			// it is (CI keeps it inside the checkout)
			if modCache != "" && path == modCache {
				return filepath.SkipDir
			}
			// A module-cache entry (name@version), in case the cache is
			// elsewhere than GOMODCACHE says
			if strings.Contains(d.Name(), "@v") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(b)
		if !strings.Contains(src, `"github.com/cloudflare/circl/sign/slhdsa"`) {
			return nil
		}
		users = append(users, path)
		for _, bad := range []string{"SignDeterministic", "NewPreHash", "PreHash", "slhdsa.PrivateKey).Sign(", "Scheme().Sign(", "sk.Sign(", "k.Sign("} {
			require.NotContains(t, src, bad, "%s uses %s", path, bad)
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(root, "protocol", "signature_slhdsa.go")}, users)

	b, err := os.ReadFile("signature_slhdsa.go")
	require.NoError(t, err)
	src := string(b)
	require.Contains(t, src, "signSLHDSAShake256s(sig, privateKey, sigMdHash, txnHash, rand.Reader, circlSLHDSASign)")
	require.Contains(t, src, "io.ReadFull(random, addrnd)")
	require.Contains(t, src, "slhdsa.SignRandomized(sk, addrnd, slhdsa.NewMessage(msg), ctx)")
	require.Equal(t, 1, strings.Count(src, "slhdsa.SignRandomized("))
}

// The signing functions release only a signature that verifies under the
// signature's own public key (AIP-061 section 4 step 8): a public key that is
// not the signing key's is refused and the signature stays unset; an empty
// public key is set to the signing key's, unless a metadata hash computed
// without it is given.
func TestSigningPublicKeyCheck(t *testing.T) {
	txn := &Transaction{Header: TransactionHeader{Principal: AccountUrl("alice", "tokens")}, Body: &BurnTokens{}}
	txnHash := txn.GetHash()

	other := sha256.Sum256([]byte("other"))
	otherSeeds := append(append(append([]byte{}, other[:]...), other[:]...), other[:]...)
	otherSeeds[40] ^= 1
	otherSK, err := SLHDSAShake256sKeyFromSeeds(otherSeeds)
	require.NoError(t, err)
	otherPK, err := SLHDSAShake256sPublicKey(otherSK)
	require.NoError(t, err)

	t.Run("SLHDSAShake256s", func(t *testing.T) {
		sk := slhdsaInternalTestKey(t)

		// A different public key
		sig := slhdsaInternalTestSig(t, sk)
		sig.PublicKey = otherPK
		err := SignSLHDSAShake256s(sig, sk, nil, txnHash)
		require.ErrorContains(t, err, "the signature's public key is not the signing key's")
		require.Nil(t, sig.Signature)

		// An empty public key with a metadata hash
		sig = slhdsaInternalTestSig(t, sk)
		sig.PublicKey = nil
		err = SignSLHDSAShake256s(sig, sk, sig.Metadata().Hash(), txnHash)
		require.ErrorContains(t, err, "the signature has no public key")
		require.Nil(t, sig.Signature)

		// An empty public key is set, and the signature verifies
		sig = slhdsaInternalTestSig(t, sk)
		want := sig.PublicKey
		sig.PublicKey = nil
		require.NoError(t, SignSLHDSAShake256s(sig, sk, nil, txnHash))
		require.Equal(t, want, sig.PublicKey)
		sig.TransactionHash = *(*[32]byte)(txnHash)
		require.True(t, sig.Verify(nil, txn))
		require.NoError(t, CheckUserSignatureStructure(sig))
	})

	t.Run("MLDSA87", func(t *testing.T) {
		seed := sha256.Sum256([]byte(t.Name()))
		pk, err := MLDSA87KeyFromSeed(seed[:])
		require.NoError(t, err)
		otherSeed := sha256.Sum256([]byte("other"))
		otherMLPK, err := MLDSA87KeyFromSeed(otherSeed[:])
		require.NoError(t, err)
		newSig := func(key []byte) *MLDSA87Signature {
			return &MLDSA87Signature{PublicKey: key, Signer: AccountUrl("alice", "book", "1"), SignerVersion: 1, Timestamp: 1}
		}

		sig := newSig(otherMLPK)
		require.ErrorContains(t, SignMLDSA87(sig, seed[:], nil, txnHash), "the signature's public key is not the signing key's")
		require.Nil(t, sig.Signature)

		sig = newSig(nil)
		require.ErrorContains(t, SignMLDSA87(sig, seed[:], sig.Metadata().Hash(), txnHash), "the signature has no public key")
		require.Nil(t, sig.Signature)

		sig = newSig(nil)
		require.NoError(t, SignMLDSA87(sig, seed[:], nil, txnHash))
		require.Equal(t, pk, sig.PublicKey)
		sig.TransactionHash = *(*[32]byte)(txnHash)
		require.True(t, sig.Verify(nil, txn))

		sig = newSig(pk)
		require.NoError(t, SignMLDSA87(sig, seed[:], nil, txnHash))
		sig.TransactionHash = *(*[32]byte)(txnHash)
		require.True(t, sig.Verify(nil, txn))
	})
}
