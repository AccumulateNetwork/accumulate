// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// preWallopsTailGolden is the outcome of TestPreWallopsWireTails at
// V2Starbase, recorded at d1b91dfc5 with the same test file.
const preWallopsTailGolden = `
key book : submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 067f: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 0601: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 0606: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 0601067f0702: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 06: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 068100: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 07010601: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 0801: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 2101: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
key book 0301: submit="" ok ok status=delivered
  delegate=acc://alice.acme/book
burn: submit="" ok ok status=delivered
authority signature : submit="unknownError: envelope(1/badRequest) a non-synthetic message cannot carry a authority signature;"
authority signature 0905: submit="unknownError: envelope(1/badRequest) a non-synthetic message cannot carry a authority signature;"
authority signature 097f: submit="unknownError: envelope(1/badRequest) a non-synthetic message cannot carry a authority signature;"
authority signature 09: submit="unknownError: envelope(1/badRequest) a non-synthetic message cannot carry a authority signature;"
authority signature 098100: submit="unknownError: envelope(1/badRequest) a non-synthetic message cannot carry a authority signature;"
authority signature 0a01: submit="unknownError: envelope(1/badRequest) a non-synthetic message cannot carry a authority signature;"
`

// AIP-058 section 12: at V2Starbase, envelopes that carry a key book or an
// authority signature with data after the fields that d1b91dfc5 decodes give
// the results recorded at d1b91dfc5, through an encode and decode of each envelope (the
// ABCI layer on main). The key book cases are SetLiteAccountDelegate
// transactions for a local delegate whose proof holds the key book followed by
// the data, with the receipt's start and anchor set to the hash of those bytes
// and no receipt entries. The authority signature cases are signature messages
// a client submits. Set PREWALLOPS_GOLDEN=print to print the outcome instead
// of comparing it.
func TestPreWallopsWireTails(t *testing.T) {
	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV2Starbase
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100)
	sim := NewSim(t,
		simulator.SimpleNetwork("PreWallopsTails", 1, 1),
		simulator.GenesisWith(GenesisTime, g),
	)

	alice := AccountUrl("alice")
	aliceKey := acctesting.GenerateKey(alice)
	MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
	CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)
	MakeAccount(t, sim.DatabaseFor(alice), &TokenAccount{Url: alice.JoinPath("tokens"), TokenUrl: AcmeUrl(), Balance: *big.NewInt(1e15)})
	book := GetAccount[*KeyBook](t, sim.DatabaseFor(alice), alice.JoinPath("book"))
	bookBytes, err := book.MarshalBinary()
	require.NoError(t, err)

	tails := []string{"", "067f", "0601", "0606", "0601067f0702", "06", "068100", "07010601", "0801", "2101", "0301"}

	var out []string
	result := func(name string, env *messaging.Envelope, txid *url.TxID) {
		// This line has no ABCI layer; encode and decode the envelope as it
		// does
		b, err := env.MarshalBinary()
		require.NoError(t, err)
		env = new(messaging.Envelope)
		require.NoError(t, env.UnmarshalBinary(b))
		sts, err := sim.S.Submit(env)
		line := fmt.Sprintf("%s: submit=%q", name, tailErrText(err))
		for _, st := range sts {
			line += fmt.Sprintf(" %v", st.Code)
		}
		sim.StepN(10)
		if txid != nil {
			line += fmt.Sprintf(" status=%v", txnStatus(t, sim, txid.Account(), txid).Code)
		}
		out = append(out, line)
	}

	// Key books in SetLiteAccountDelegate proofs
	for _, tail := range tails {
		b, err := hex.DecodeString(tail)
		require.NoError(t, err)
		data := append(append([]byte{}, bookBytes...), b...)
		proofBook := new(KeyBook)
		require.NoError(t, proofBook.UnmarshalBinary(data))
		h := sha256.Sum256(data)

		liteKey := acctesting.GenerateKey("Lite", tail)
		lite := acctesting.AcmeLiteAddressStdPriv(liteKey)
		MakeAccount(t, sim.DatabaseFor(lite), &LiteIdentity{Url: lite.RootIdentity(), CreditBalance: 1e9})
		MakeAccount(t, sim.DatabaseFor(lite), &LiteTokenAccount{Url: lite, TokenUrl: AcmeUrl(), Balance: *big.NewInt(100)})

		env := MustBuild(t, build.Transaction().For(lite).
			Body(&SetLiteAccountDelegate{
				Delegate: alice.JoinPath("book"),
				Proof:    &KeyBookProof{KeyBook: proofBook, Receipt: &merkle.Receipt{Start: h[:], Anchor: h[:]}},
			}).
			SignWith(lite).Version(1).Timestamp(1).PrivateKey(liteKey))
		result("key book "+tail, env, env.Transaction[0].ID())

		delegate := GetAccount[*LiteTokenAccount](t, sim.DatabaseFor(lite), lite).Delegate
		out = append(out, fmt.Sprintf("  delegate=%v", delegate))
	}

	// Authority signatures submitted by a client
	txn := MustBuild(t, build.Transaction().For(alice, "tokens").
		BurnTokens(1, AcmePrecisionPower).
		SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
	result("burn", txn, txn.Transaction[0].ID())
	sigBytes, err := (&AuthoritySignature{
		Origin:    alice.JoinPath("book", "1"),
		Authority: alice.JoinPath("book"),
		Vote:      VoteTypeAccept,
		TxID:      txn.Transaction[0].ID(),
		Cause:     txn.Transaction[0].ID(),
	}).MarshalBinary()
	require.NoError(t, err)
	for _, tail := range []string{"", "0905", "097f", "09", "098100", "0a01"} {
		b, err := hex.DecodeString(tail)
		require.NoError(t, err)
		sig := new(AuthoritySignature)
		require.NoError(t, sig.UnmarshalBinary(append(append([]byte{}, sigBytes...), b...)))
		result("authority signature "+tail, &messaging.Envelope{Messages: []messaging.Message{
			&messaging.TransactionMessage{Transaction: txn.Transaction[0]},
			&messaging.SignatureMessage{Signature: sig, TxID: txn.Transaction[0].ID()},
		}}, nil)
	}

	got := "\n" + strings.Join(out, "\n") + "\n"
	if os.Getenv("PREWALLOPS_GOLDEN") == "print" {
		fmt.Printf("PREWALLOPS_GOLDEN_BEGIN%sPREWALLOPS_GOLDEN_END\n", got)
		return
	}
	require.Equal(t, preWallopsTailGolden, got)
}

// tailErrText returns the code and message of a submission error, without the
// call stack (which holds source paths).
func tailErrText(err error) string {
	if err == nil {
		return ""
	}
	var e *errors.Error
	if errors.As(err, &e) {
		return fmt.Sprintf("%v: %s", e.Code, e.Message)
	}
	var v struct{ Message, Code string }
	if json.Unmarshal([]byte(err.Error()), &v) == nil && v.Message != "" {
		return v.Code + ": " + v.Message
	}
	return err.Error()
}
