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
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
	acctesting "gitlab.com/accumulatenetwork/accumulate/test/testing"
)

// Once the network turns on KourouPatch1, UpdateKey changes the page version,
// as every other change to a page's keys does, so a page version identifies
// the page's keys. Under v2-kourou without the patch the version is unchanged,
// so blocks executed before the patch replay as they did.
func TestUpdateKeyChangesPageVersion(t *testing.T) {
	run := func(t *testing.T, patch uint64) *KeyPage {
		alice := url.MustParse("alice")
		aliceKey := acctesting.GenerateKey(alice, "main")
		otherKey := acctesting.GenerateKey(alice, "other")

		sim := NewSim(t,
			simulator.SimpleNetwork(t.Name(), 1, 1),
			simulator.GenesisWith(GenesisTime, &core.GlobalValues{
				ExecutorVersion: ExecutorVersionV2Kourou,
				Globals:         &NetworkGlobals{KourouPatch: patch},
			}),
		)
		MakeIdentity(t, sim.DatabaseFor(alice), alice, aliceKey[32:])
		CreditCredits(t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"), 1e9)

		st := sim.BuildAndSubmitSuccessfully(
			build.Transaction().
				For(alice, "book", "1").
				UpdateKey(otherKey, SignatureTypeED25519).
				SignWith(alice, "book", "1").Version(1).Timestamp(1).PrivateKey(aliceKey))
		sim.StepUntil(
			Txn(st[0].TxID).Succeeds())

		page := GetAccount[*KeyPage](t, sim.DatabaseFor(alice), alice.JoinPath("book", "1"))
		_, _, ok := page.EntryByKey(otherKey[32:])
		require.True(t, ok, "the key changed")
		return page
	}

	t.Run("Patched", func(t *testing.T) {
		require.Equal(t, uint64(2), run(t, network.KourouPatch1).Version)
	})
	t.Run("Kourou", func(t *testing.T) {
		require.Equal(t, uint64(1), run(t, 0).Version)
	})
}
