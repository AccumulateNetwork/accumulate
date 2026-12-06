// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	. "gitlab.com/accumulatenetwork/accumulate/test/helpers"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// heldNetworkUpdates holds the envelopes the Directory Network dispatches to a
// BVN that carry a network account update, while armed.
type heldNetworkUpdates struct {
	sync.Mutex
	armed bool
	bvn   string
	envs  []*messaging.Envelope

	// activationOnly holds only the updates that carry an
	// ActivateProtocolVersion; the others pass and are recorded in passed
	activationOnly bool
	passed         []*messaging.Envelope
}

func (h *heldNetworkUpdates) intercept(_ context.Context, env *messaging.Envelope) (bool, error) {
	h.Lock()
	defer h.Unlock()
	if !h.armed {
		return true, nil
	}
	for _, msg := range env.Messages {
		syn, ok := msg.(*messaging.SyntheticMessage)
		if !ok {
			continue
		}
		seq, ok := syn.Message.(*messaging.SequencedMessage)
		if !ok || !PartitionUrl(h.bvn).Equal(seq.Destination) {
			continue
		}
		update, ok := seq.Message.(*messaging.NetworkUpdate)
		if !ok {
			continue
		}
		if h.activationOnly && !carriesActivation(update) {
			h.passed = append(h.passed, env.Copy())
			return true, nil
		}
		h.envs = append(h.envs, env.Copy())
		return false, nil
	}
	return true, nil
}

func carriesActivation(update *messaging.NetworkUpdate) bool {
	for _, a := range update.Accounts {
		if _, ok := a.Body.(*ActivateProtocolVersion); ok {
			return true
		}
	}
	return false
}

func (h *heldNetworkUpdates) count() int {
	h.Lock()
	defer h.Unlock()
	return len(h.envs)
}

// heldBodies returns the transaction bodies of the held network updates, in
// order.
func (h *heldNetworkUpdates) heldBodies() []TransactionBody {
	h.Lock()
	defer h.Unlock()
	var bodies []TransactionBody
	for _, env := range h.envs {
		for _, msg := range env.Messages {
			syn, ok := msg.(*messaging.SyntheticMessage)
			if !ok {
				continue
			}
			seq, ok := syn.Message.(*messaging.SequencedMessage)
			if !ok {
				continue
			}
			if update, ok := seq.Message.(*messaging.NetworkUpdate); ok {
				for _, a := range update.Accounts {
					bodies = append(bodies, a.Body)
				}
			}
		}
	}
	return bodies
}

// AIP-058 section 8 with the Directory Network at V2Wallops and a BVN at
// V2Starbase. The network starts at V2Starbase. The DN activates V2Wallops and
// then sets (and, in the second case, removes) a policy on its operator book.
// The network updates the DN sends to the BVN, the activation and the policy
// changes, are held back and then delivered to the BVN in one block, in order,
// as a proposer may include them. The BVN executes them through the normal
// pipeline (synthetic message, network update, UpdateKeyPage) with V2Starbase
// active: the activation makes V2Wallops pending, and the policy updates pass
// the envelope check and are applied. The simulator runs every partition at
// the version the network activates, so this is the closest it comes to a DN
// and a BVN at different versions.
func TestSigPolicyOperatorsMixedVersions(t *testing.T) {
	for _, remove := range []bool{false, true} {
		name := "set"
		if remove {
			name = "set and remove"
		}
		t.Run(name, func(t *testing.T) {
			held := &heldNetworkUpdates{bvn: "BVN0"}
			g := new(core.GlobalValues)
			g.ExecutorVersion = ExecutorVersionV2Starbase
			g.Globals = new(NetworkGlobals)
			g.Globals.OperatorAcceptThreshold.Set(1, 100)
			sim := NewSim(t,
				simulator.SimpleNetwork(t.Name(), 1, 1),
				simulator.GenesisWith(GenesisTime, g),
				simulator.CaptureDispatchedMessages(held.intercept),
			)
			version := func(partition string) ExecutorVersion {
				return sim.NetworkStatus(api.NetworkStatusOptions{Partition: partition}).ExecutorVersion
			}
			dnPage := DnUrl().JoinPath(Operators, "1")
			bvnBook := PartitionUrl("BVN0").JoinPath(Operators)
			var timestamp uint64

			// The DN activates V2Wallops; its update to the BVN is held
			held.Lock()
			held.armed = true
			held.Unlock()
			st := sim.SubmitTxnSuccessfully(MustBuild(t,
				build.Transaction().For(DnUrl()).ActivateProtocolVersion(ExecutorVersionV2Wallops).
					SignWith(dnPage).Version(1).Timestamp(&timestamp).Signer(sim.SignWithNode(Directory, 0))))
			sim.StepUntil(Txn(st.TxID).Succeeds())
			for i := 0; i < 50 && held.count() == 0; i++ {
				sim.Step()
			}
			require.Equal(t, ExecutorVersionV2Wallops, version(Directory))
			require.Equal(t, ExecutorVersionV2Starbase, version("BVN0"))
			require.Positive(t, held.count(), "the activation was not dispatched")

			// The DN sets a policy on its operator book
			n := held.count()
			st = sim.SubmitTxnSuccessfully(MustBuild(t,
				build.Transaction().For(dnPage).UpdateKeyPage().SetSignaturePolicy(fams(famE, famM), fams(famE)).
					SignWith(dnPage).Version(1).Timestamp(&timestamp).Signer(sim.SignWithNode(Directory, 0))))
			sim.StepUntil(Txn(st.TxID).Succeeds())
			dnBook := GetAccount[*KeyBook](t, sim.Database(Directory), DnUrl().JoinPath(Operators))
			require.Equal(t, fams(famE, famM), dnBook.AcceptedFamilies)
			require.Equal(t, fams(famE), dnBook.RequiredFamilies)
			for i := 0; i < 50 && held.count() == n; i++ {
				sim.Step()
			}
			require.Greater(t, held.count(), n, "the policy update was not dispatched")

			if remove {
				n = held.count()
				st = sim.SubmitTxnSuccessfully(MustBuild(t,
					build.Transaction().For(dnPage).UpdateKeyPage().SetSignaturePolicy(nil, nil).
						SignWith(dnPage).Version(2).Timestamp(&timestamp).Signer(sim.SignWithNode(Directory, 0))))
				sim.StepUntil(Txn(st.TxID).Succeeds())
				require.False(t, GetAccount[*KeyBook](t, sim.Database(Directory), DnUrl().JoinPath(Operators)).HasSignaturePolicy())
				for i := 0; i < 50 && held.count() == n; i++ {
					sim.Step()
				}
				require.Greater(t, held.count(), n, "the removal was not dispatched")
			}

			// The held updates are the activation and the policy changes
			var activations, policies int
			for _, body := range held.heldBodies() {
				switch body := body.(type) {
				case *ActivateProtocolVersion:
					require.Equal(t, ExecutorVersionV2Wallops, body.Version)
					require.Zero(t, policies, "a policy update precedes the activation")
					activations++
				case *UpdateKeyPage:
					for _, op := range body.Operation {
						if _, ok := op.(*SetSignaturePolicyKeyPageOperation); ok {
							policies++
						}
					}
				}
			}
			require.Equal(t, 1, activations)
			if remove {
				require.Equal(t, 2, policies)
			} else {
				require.Equal(t, 1, policies)
			}

			// The BVN is still at V2Starbase, without the policy
			require.Equal(t, ExecutorVersionV2Starbase, version("BVN0"))
			require.False(t, GetAccount[*KeyBook](t, sim.Database("BVN0"), bvnBook).HasSignaturePolicy())

			// Deliver the held updates to the BVN in one block, in order
			held.Lock()
			held.armed = false
			envs := held.envs
			held.envs = nil
			held.Unlock()
			injected := false
			sim.SetBlockHook("BVN0", func(_ execute.BlockParams, blockEnvs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
				injected = true
				return append(blockEnvs, envs...), false
			})
			sim.Step()
			require.True(t, injected)

			// The BVN applied the policy changes in that block, with
			// V2Starbase active; V2Wallops is active from the next block
			bvn := GetAccount[*KeyBook](t, sim.Database("BVN0"), bvnBook)
			if remove {
				require.False(t, bvn.HasSignaturePolicy())
			} else {
				require.Equal(t, fams(famE, famM), bvn.AcceptedFamilies)
				require.Equal(t, fams(famE), bvn.RequiredFamilies)
			}
			require.Equal(t, ExecutorVersionV2Wallops, version("BVN0"))

			// The operator threshold rule holds on both partitions
			for _, part := range []string{Directory, "BVN0"} {
				page := GetAccount[*KeyPage](t, sim.Database(part), PartitionUrl(part).JoinPath(Operators, "1"))
				require.Equal(t, g.Globals.OperatorAcceptThreshold.Threshold(len(page.Keys)), page.AcceptThreshold, part)
			}

			// The network keeps running and both books stay equal
			sim.StepN(20)
			dn := GetAccount[*KeyBook](t, sim.Database(Directory), DnUrl().JoinPath(Operators))
			bvn = GetAccount[*KeyBook](t, sim.Database("BVN0"), bvnBook)
			require.Equal(t, dn.AcceptedFamilies, bvn.AcceptedFamilies)
			require.Equal(t, dn.RequiredFamilies, bvn.RequiredFamilies)
		})
	}
}

// AIP-058 section 8, recovery: the DN's policy update reaches the BVN before
// the DN's activation of V2Wallops does. The BVN, at V2Starbase with nothing
// pending, rejects the envelope as a whole, as the release before V2Wallops
// would, and records nothing. Once the activation is delivered and active,
// synthetic healing delivers the policy update again, the BVN applies it and
// its sequence from the DN advances past it.
func TestSigPolicyOperatorsRecoveryAfterActivation(t *testing.T) {
	held := &heldNetworkUpdates{bvn: "BVN0", activationOnly: true}
	g := new(core.GlobalValues)
	g.ExecutorVersion = ExecutorVersionV2Starbase
	g.Globals = new(NetworkGlobals)
	g.Globals.OperatorAcceptThreshold.Set(1, 100)
	sim := NewSim(t,
		simulator.SimpleNetwork(t.Name(), 1, 1),
		simulator.GenesisWith(GenesisTime, g),
		simulator.CaptureDispatchedMessages(held.intercept),
	)
	version := func(partition string) ExecutorVersion {
		return sim.NetworkStatus(api.NetworkStatusOptions{Partition: partition}).ExecutorVersion
	}
	dnPage := DnUrl().JoinPath(Operators, "1")
	bvnBook := PartitionUrl("BVN0").JoinPath(Operators)
	fromDN := func() *PartitionSyntheticLedger {
		ledger := GetAccount[*SyntheticLedger](t, sim.Database("BVN0"), PartitionUrl("BVN0").JoinPath(Synthetic))
		for _, p := range ledger.Sequence {
			if p.Url.Equal(DnUrl()) {
				return p
			}
		}
		return &PartitionSyntheticLedger{}
	}
	var timestamp uint64

	// step executes a block. The only error allowed is the BVN's rejection of
	// the policy update's envelope, which the dispatcher reports.
	var rejected int
	step := func() {
		t.Helper()
		err := sim.S.Step()
		if err != nil {
			require.ErrorContains(t, err, "unsupported key page operation setSignaturePolicy")
			rejected++
		}
	}

	// The DN activates V2Wallops; its update to the BVN is held
	held.Lock()
	held.armed = true
	held.Unlock()
	st := sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(DnUrl()).ActivateProtocolVersion(ExecutorVersionV2Wallops).
			SignWith(dnPage).Version(1).Timestamp(&timestamp).Signer(sim.SignWithNode(Directory, 0))))
	sim.StepUntil(Txn(st.TxID).Succeeds())
	for i := 0; i < 50 && held.count() == 0; i++ {
		sim.Step()
	}
	require.Positive(t, held.count(), "the activation was not dispatched")
	require.Equal(t, ExecutorVersionV2Wallops, version(Directory))

	// The DN sets a policy; the update reaches the BVN first
	st = sim.SubmitTxnSuccessfully(MustBuild(t,
		build.Transaction().For(dnPage).UpdateKeyPage().SetSignaturePolicy(fams(famE, famM), fams(famE)).
			SignWith(dnPage).Version(1).Timestamp(&timestamp).Signer(sim.SignWithNode(Directory, 0))))
	sim.StepUntil(Txn(st.TxID).Succeeds())
	var policyEnv *messaging.Envelope
	var policySeq uint64
	for i := 0; i < 50 && policyEnv == nil; i++ {
		step()
		held.Lock()
		for _, env := range held.passed {
			for _, msg := range env.Messages {
				syn, ok := msg.(*messaging.SyntheticMessage)
				if !ok {
					continue
				}
				seq := syn.Message.(*messaging.SequencedMessage)
				for _, a := range seq.Message.(*messaging.NetworkUpdate).Accounts {
					if _, ok := a.Body.(*UpdateKeyPage); ok {
						policyEnv, policySeq = env, seq.Number
					}
				}
			}
		}
		held.Unlock()
	}
	require.NotNil(t, policyEnv, "the policy update was not dispatched")
	for i := 0; i < 10; i++ {
		step()
	}

	// The BVN rejected it as a whole and recorded nothing
	require.Positive(t, rejected, "the BVN did not reject the policy update")
	_, err := sim.S.SubmitTo("BVN0", policyEnv.Copy())
	require.ErrorContains(t, err, "unsupported key page operation setSignaturePolicy")
	require.Equal(t, ExecutorVersionV2Starbase, version("BVN0"))
	require.False(t, GetAccount[*KeyBook](t, sim.Database("BVN0"), bvnBook).HasSignaturePolicy())
	require.Less(t, fromDN().Delivered, policySeq)

	// The activation arrives; healing delivers the policy update again
	held.Lock()
	held.armed = false
	envs := held.envs
	held.envs = nil
	held.Unlock()
	sim.SetBlockHook("BVN0", func(_ execute.BlockParams, blockEnvs []*messaging.Envelope) ([]*messaging.Envelope, bool) {
		return append(blockEnvs, envs...), false
	})
	step()
	require.Equal(t, ExecutorVersionV2Wallops, version("BVN0"))

	for i := 0; i < 200 && !GetAccount[*KeyBook](t, sim.Database("BVN0"), bvnBook).HasSignaturePolicy(); i++ {
		step()
	}
	bvn := GetAccount[*KeyBook](t, sim.Database("BVN0"), bvnBook)
	require.Equal(t, fams(famE, famM), bvn.AcceptedFamilies, "healing did not apply the policy")
	require.Equal(t, fams(famE), bvn.RequiredFamilies)
	require.GreaterOrEqual(t, fromDN().Delivered, policySeq, "the sequence did not advance")
	page := GetAccount[*KeyPage](t, sim.Database("BVN0"), bvnBook.JoinPath("1"))
	require.Equal(t, g.Globals.OperatorAcceptThreshold.Threshold(len(page.Keys)), page.AcceptThreshold)
}
