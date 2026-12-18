// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// An identity named like a partition, in another case, is the same account as
// the partition's identity, because account identity ignores case. Once the
// network turns on KourouPatch1 it is refused like the lowercase name. Under
// v2-kourou without the patch it is created, as before. An ordinary name is
// created either way.
func TestReservedIdentityNameInAnotherCase(t *testing.T) {
	create := func(t *testing.T, patch uint64, name string) (errors.Status, string) {
		lite := acctesting.GenerateKey("lite")
		liteUrl := acctesting.AcmeLiteAddressStdPriv(lite)
		sim := NewSim(t,
			simulator.SimpleNetwork(t.Name(), 1, 1),
			simulator.GenesisWith(GenesisTime, &core.GlobalValues{
				ExecutorVersion: ExecutorVersionV2Kourou,
				Globals:         &NetworkGlobals{KourouPatch: patch},
			}),
		)
		MakeLiteTokenAccount(t, sim.DatabaseFor(liteUrl), lite[32:], AcmeUrl())
		CreditCredits(t, sim.DatabaseFor(liteUrl), liteUrl.RootIdentity(), 1e9)

		adi := url.MustParse(name)
		key := acctesting.GenerateKey(name)
		st := sim.BuildAndSubmitTxn(
			build.Transaction().For(liteUrl).
				CreateIdentity(adi).WithKey(key, SignatureTypeED25519).WithKeyBook(adi, "book").
				SignWith(liteUrl).Version(1).Timestamp(1).PrivateKey(lite))
		if st.Error != nil {
			// Refused when submitted
			return st.Code, st.Error.Message
		}
		if patch >= network.KourouPatch1 && name != "acc://alice.acme" {
			sim.StepUntil(Txn(st.TxID).Fails())
		} else {
			sim.StepUntil(Txn(st.TxID).Succeeds())
		}
		r := sim.QueryTransaction(st.TxID, nil)
		var msg string
		if r.Error != nil {
			msg = r.Error.Message
		}
		return r.Status, msg
	}

	t.Run("Patched", func(t *testing.T) {
		code, msg := create(t, network.KourouPatch1, "acc://BVN-BVN7.acme")
		require.Equal(t, errors.BadRequest, code)
		require.Contains(t, msg, "is a reserved URL")
	})
	t.Run("PatchedHonest", func(t *testing.T) {
		code, _ := create(t, network.KourouPatch1, "acc://alice.acme")
		require.Equal(t, errors.Delivered, code)
	})
	t.Run("Kourou", func(t *testing.T) {
		code, _ := create(t, 0, "acc://BVN-BVN7.acme")
		require.Equal(t, errors.Delivered, code)
	})
}
