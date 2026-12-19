// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, a transaction whose header encodes to
// exactly 64 bytes is refused, as one whose body does already is, and a
// signature for it does not record it as pending. Headers of 63 and 65 bytes
// are accepted. Under v2-kourou without the patch a 64-byte header is still
// accepted, so blocks executed before the patch replay as they did.
func TestHeader64Bytes(t *testing.T) {
	t.Run("Patched", func(t *testing.T) {
		require.False(t, header64Pending(t, network.KourouPatch1, 64, false), "a 64-byte header is pending")
		require.True(t, header64Pending(t, network.KourouPatch1, 63, false), "a 63-byte header is refused")
		require.True(t, header64Pending(t, network.KourouPatch1, 65, false), "a 65-byte header is refused")
		require.False(t, header64Pending(t, network.KourouPatch1, 64, true), "a 64-byte header put in a block past validation is pending")
	})
	t.Run("Kourou", func(t *testing.T) {
		require.True(t, header64Pending(t, 0, 64, false), "a 64-byte header is no longer pending")
	})
}

// header64Pending submits a WriteData whose header is size bytes long, with a
// principal that does not exist and an initiator that matches no signature,
// signed once by a 2-of-2 page. With inBlock it is put in a block past
// validation instead of submitted. It returns whether the transaction is on the
// signing book's pending list.
func header64Pending(t *testing.T, patch uint64, size int, inBlock bool) bool {
	mal := AccountUrl("mallory")
	k1 := acctesting.GenerateKey(mal, 1)
	k2 := acctesting.GenerateKey(mal, 2)
	book := mal.JoinPath("book")
	page := book.JoinPath("1")

	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, &core.GlobalValues{
			ExecutorVersion: ExecutorVersionV2Kourou,
			Globals:         &NetworkGlobals{KourouPatch: patch},
		}),
	)
	MakeIdentity(t, sim.DatabaseFor(mal), mal, k1[32:], k2[32:])
	CreditCredits(t, sim.DatabaseFor(mal), page, 1e12)
	UpdateAccount(t, sim.DatabaseFor(mal), page, func(p *KeyPage) { p.AcceptThreshold = 2 })

	txn := &Transaction{
		Header: TransactionHeader{Principal: url.MustParse("acc://a")},
		Body:   &WriteData{Entry: &DoubleHashDataEntry{Data: [][]byte{[]byte("x")}}},
	}
	for i := range txn.Header.Initiator {
		txn.Header.Initiator[i] = byte(0xA0 + i)
	}
	var hdr []byte
	for n := 0; n < 64 && len(hdr) != size; n++ {
		txn.Header.Memo = strings.Repeat("m", n)
		b, err := txn.Header.MarshalBinary()
		require.NoError(t, err)
		hdr = b
	}
	require.Len(t, hdr, size)

	env, err := build.SignatureForTransaction(txn).Url(page).Version(1).Timestamp(1).PrivateKey(k1).Done()
	require.NoError(t, err)
	if inBlock {
		sim.S.SetNodeBlockHook("BVN0", func(_ int, _ execute.BlockParams, envs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
			return append(envs, env), false
		})
	} else {
		_, _ = sim.SubmitRaw(env)
	}
	sim.StepN(10)

	h := env.Transaction[0].ID().Hash()
	var found bool
	View(t, sim.DatabaseFor(mal), func(batch *database.Batch) {
		pending, err := batch.Account(book).Pending().Get()
		require.NoError(t, err)
		for _, p := range pending {
			if p.Hash() == h {
				found = true
			}
		}
	})
	return found
}

// A network update the executor builds for a partition account is not refused
// for a 64-byte header once KourouPatch1 is on: the refusal is only for
// transactions users submit. The update of bvn-Apollo.acme/globals, with its
// cause as the initiator, has a 64-byte header, so without the exemption
// Apollo's globals would drift from the directory's (#1342 review).
func TestHeader64BytesNetworkUpdate(t *testing.T) {
	txn := &Transaction{Header: TransactionHeader{Principal: PartitionUrl("Apollo").JoinPath(Globals), Initiator: [32]byte{1}}, Body: new(WriteData)}
	require.True(t, txn.HeaderIs64Bytes(), "the network update of Apollo's globals has a 64-byte header")

	net := simulator.NewSimpleNetwork(t.Name(), 2, 1)
	net.Bvns[0].Id = "Apollo"
	net.Bvns[1].Id = "Cyclops"
	g := &core.GlobalValues{
		ExecutorVersion: ExecutorVersionV2Kourou,
		Globals:         &NetworkGlobals{KourouPatch: network.KourouPatch1},
	}
	g.Globals.OperatorAcceptThreshold.Set(1, 100) // Use a small number so M = 1
	sim := NewSim(t,
		simulator.WithNetwork(net),
		simulator.GenesisWith(GenesisTime, g),
	)
	sim.StepN(5)

	// Change the globals on the directory
	dn := GetAccount[*DataAccount](t, sim.Database(Directory), DnUrl().JoinPath(Globals))
	globals := new(core.GlobalValues)
	require.NoError(t, globals.ParseGlobals(dn.Entry))
	require.True(t, globals.Globals.KourouPatch >= network.KourouPatch1)
	globals.Globals.OperatorAcceptThreshold.Set(1, 99)
	entry := &DoubleHashDataEntry{Data: globals.FormatGlobals().GetData()}

	st := sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(DnUrl(), Globals).
			WriteData().Entry(entry).ToState().
			SignWith(DnUrl(), Operators, "1").Version(1).Timestamp(1).Signer(sim.SignWithNode(Directory, 0))))
	sim.StepUntil(Txn(st.TxID).Succeeds())
	sim.StepN(20)

	// Every partition applies the update, Apollo included
	for _, part := range []string{"Apollo", "Cyclops"} {
		acct := GetAccount[*DataAccount](t, sim.Database(part), PartitionUrl(part).JoinPath(Globals))
		require.Equal(t, entry.Hash(), acct.Entry.Hash(), "%s's globals do not match the directory's", part)
	}
}

// CheckTx follows the same activation as execution: before KourouPatch1 it
// accepts a user transaction with a 64-byte header into the mempool, and once
// the patch is on it refuses it.
func TestHeader64BytesCheckTx(t *testing.T) {
	submit := func(patch uint64) error {
		mal := AccountUrl("mallory")
		k1 := acctesting.GenerateKey(mal, 1)
		page := mal.JoinPath("book", "1")
		sim := NewSim(t,
			simulator.SimpleNetwork(t.Name(), 1, 1),
			simulator.GenesisWith(GenesisTime, &core.GlobalValues{
				ExecutorVersion: ExecutorVersionV2Kourou,
				Globals:         &NetworkGlobals{KourouPatch: patch},
			}),
			simulator.UseABCI(),
		)
		MakeIdentity(t, sim.DatabaseFor(mal), mal, k1[32:])
		CreditCredits(t, sim.DatabaseFor(mal), page, 1e12)

		var txn *Transaction
		for n := 0; n < 64 && (txn == nil || !txn.HeaderIs64Bytes()); n++ {
			txn = &Transaction{
				Header: TransactionHeader{Principal: mal.JoinPath("data"), Memo: strings.Repeat("m", n)},
				Body:   &WriteData{Entry: &DoubleHashDataEntry{Data: [][]byte{[]byte("x")}}},
			}
			txn.Header.Initiator[0] = 1
		}
		require.True(t, txn.HeaderIs64Bytes())

		env, err := build.SignatureForTransaction(txn).Url(page).Version(1).Timestamp(1).PrivateKey(k1).Done()
		require.NoError(t, err)
		_, err = sim.S.Submit(env)
		return err
	}

	require.NoError(t, submit(0), "CheckTx refuses a 64-byte header before KourouPatch1")
	err := submit(network.KourouPatch1)
	require.Error(t, err, "CheckTx accepts a 64-byte header after KourouPatch1")
	require.Contains(t, err.Error(), "header is 64 bytes long")
}
