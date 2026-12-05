// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package xtest

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
	_ "unsafe" // go:linkname

	"github.com/cloudflare/circl/sign/slhdsa"
	"github.com/stretchr/testify/require"
	tob "github.com/trailofbits/go-slh-dsa/slh_dsa"
)

// FIPS 205 Algorithms 19 and 20 in CIRCL v1.6.4 (sign/slhdsa/internal.go).
//
//go:linkname circlSignInternal github.com/cloudflare/circl/sign/slhdsa.slhSignInternal
func circlSignInternal(sk *slhdsa.PrivateKey, message, addRand []byte) ([]byte, error)

//go:linkname circlVerifyInternal github.com/cloudflare/circl/sign/slhdsa.slhVerifyInternal
func circlVerifyInternal(pub *slhdsa.PublicKey, message, sigBytes []byte) bool

type acvpTest struct {
	TcID                 int    `json:"tcId"`
	Pk                   string `json:"pk"`
	Sk                   string `json:"sk"`
	Message              string `json:"message"`
	Context              string `json:"context"`
	AdditionalRandomness string `json:"additionalRandomness"`
	Signature            string `json:"signature"`
	TestPassed           *bool  `json:"testPassed"`
	Reason               string `json:"reason"`
}

type acvpGroup struct {
	ParameterSet  string     `json:"parameterSet"`
	Deterministic bool       `json:"deterministic"`
	Interface     string     `json:"signatureInterface"`
	PreHash       string     `json:"preHash"`
	Tests         []acvpTest `json:"tests"`
}

func loadACVP(t *testing.T) (sigGen, sigVer []acvpGroup) {
	b, err := os.ReadFile("../../protocol/testdata/acvp-slhdsa-shake256s.json")
	require.NoError(t, err)
	var file struct {
		Commit string `json:"commit"`
		SigGen struct {
			TestGroups []acvpGroup `json:"testGroups"`
		} `json:"sigGen"`
		SigVer struct {
			TestGroups []acvpGroup `json:"testGroups"`
		} `json:"sigVer"`
	}
	require.NoError(t, json.Unmarshal(b, &file))
	require.Equal(t, "c719d09ba78c58c8a2083f0967c23fafb2e088bc", file.Commit)
	return file.SigGen.TestGroups, file.SigVer.TestGroups
}

func unhex(t testing.TB, s string) []byte {
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// The ACVP internal-interface vectors (slh_sign_internal, slh_verify_internal)
// through CIRCL.
func TestACVPInternal(t *testing.T) {
	sigGen, sigVer := loadACVP(t)
	var gen, ver int
	for _, g := range sigGen {
		if g.Interface != "internal" {
			continue
		}
		require.Equal(t, "SLH-DSA-SHAKE-256s", g.ParameterSet)
		for _, c := range g.Tests {
			gen++
			sk := &slhdsa.PrivateKey{ID: slhdsa.SHAKE_256s}
			require.NoError(t, sk.UnmarshalBinary(unhex(t, c.Sk)))
			pk := &slhdsa.PublicKey{ID: slhdsa.SHAKE_256s}
			require.NoError(t, pk.UnmarshalBinary(unhex(t, c.Pk)))
			addRand := unhex(t, c.AdditionalRandomness)
			if g.Deterministic {
				// The deterministic variant: addrnd = PK.seed
				require.Empty(t, addRand)
				addRand = unhex(t, c.Pk)[:32]
			}
			got, err := circlSignInternal(sk, unhex(t, c.Message), addRand)
			require.NoError(t, err)
			require.Equal(t, unhex(t, c.Signature), got, "tc %d", c.TcID)
			require.True(t, circlVerifyInternal(pk, unhex(t, c.Message), got), "tc %d", c.TcID)
		}
	}
	for _, g := range sigVer {
		if g.Interface != "internal" {
			continue
		}
		for _, c := range g.Tests {
			ver++
			pk := &slhdsa.PublicKey{ID: slhdsa.SHAKE_256s}
			require.NoError(t, pk.UnmarshalBinary(unhex(t, c.Pk)))
			ok := circlVerifyInternal(pk, unhex(t, c.Message), unhex(t, c.Signature))
			require.Equal(t, *c.TestPassed, ok, "tc %d: %s", c.TcID, c.Reason)
		}
	}
	t.Logf("ACVP internal interface: %d sigGen, %d sigVer", gen, ver)
	require.Equal(t, 2, gen)
	require.Equal(t, 2, ver)
}

// The ACVP external pure vectors through go-slh-dsa: the second
// implementation agrees with NIST on the vectors the protocol's backend is
// tested with.
func TestACVPExternalSecondImplementation(t *testing.T) {
	params := tob.SlhDsaShake_256s()
	sigGen, sigVer := loadACVP(t)
	var gen, ver int
	for _, g := range sigGen {
		if g.Interface != "external" || g.PreHash != "pure" || !g.Deterministic {
			continue
		}
		for _, c := range g.Tests {
			gen++
			sk, err := tob.LoadSecretKey(params, unhex(t, c.Sk))
			require.NoError(t, err)
			got, err := tob.SLHSignDeterministic(unhex(t, c.Message), unhex(t, c.Context), sk)
			require.NoError(t, err)
			require.Equal(t, unhex(t, c.Signature), got.Bytes(), "tc %d", c.TcID)
		}
	}
	for _, g := range sigVer {
		if g.Interface != "external" {
			continue
		}
		for _, c := range g.Tests {
			ver++
			ok := tobVerify(unhex(t, c.Pk), unhex(t, c.Message), unhex(t, c.Signature), unhex(t, c.Context))
			require.Equal(t, *c.TestPassed, ok, "tc %d: %s", c.TcID, c.Reason)
		}
	}
	t.Logf("ACVP external interface through go-slh-dsa: %d sigGen, %d sigVer", gen, ver)
	require.Equal(t, 2, gen)
	require.Equal(t, 7, ver)
}

func tobVerify(pk, m, sig, ctx []byte) bool {
	params := tob.SlhDsaShake_256s()
	k, err := tob.LoadPublicKey(params, pk)
	if err != nil {
		return false
	}
	s, err := tob.LoadSignature(params, sig)
	if err != nil {
		return false
	}
	return tob.SLHVerify(m, s, ctx, k)
}
