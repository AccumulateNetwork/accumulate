// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package run

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
	apiv3 "gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3/jsonrpc"
	"gitlab.com/accumulatenetwork/accumulate/pkg/build"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A VALIDATOR PROMOTED THROUGH THE DIRECTORY JOINS ITS BVN'S COMMITTEE, AND
// THE BVN ACCEPTS ITS HEADERS (#4059).
//
// Filed 2026-07-15 against v2-kourou: a WriteData to dn.acme/network that
// promoted a follower executed on the Directory and updated the Directory's
// committee, but the BVN's network version stayed 0, its committee never
// changed, and the promoted node's BVN headers were refused (`unknown
// validator`, `Header epoch mismatch`).
//
// This runs the daemon's own start path -- real DAG-BFT nodes, real
// executors, the real DN→BVN dispatch -- with one validator and one follower
// on BVN1. The follower is in the genesis definition, inactive. The operator
// promotes it on BVN1 through the Directory, and the test reads, over the
// API, what each step leaves in state:
//
//  1. bvn1.acme/network holds the new definition, at its version, with the
//     follower active on BVN1: the definition reached the BVN's executor.
//  2. From v2-canaveral, BVN1's ledger records the round the new committee
//     takes over at (#4593), and the previous committee is the genesis one.
//  3. BVN1 keeps committing blocks past that round. With two validators of
//     stake one each, a certificate needs both votes (quorum ⌈2·2/3⌉ = 2),
//     so every round past activation needs the promoted node's votes and its
//     certified header: a BVN that refused its headers, or that never
//     updated the committee the promoted node uses, would stop there.
//
// Before v2-canaveral only step 1 is asserted. There a change replaces the
// committee at once, at the block each node executes it in, so the rounds in
// flight at the switch are authored at the old epoch and verified at the new:
// on this netsim BVN1 stops a round after the switch, with each node's
// old-epoch certificate of that round refused and no way to author it again
// (#4593, #4162 item 13). That is what v2-canaveral's activation round
// fixes, so it is not asserted against the older version.
func TestAPromotionThroughTheDirectoryReachesTheBVNCommittee(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a netsim")
	}

	for _, v := range []protocol.ExecutorVersion{protocol.ExecutorVersionV2Kourou, protocol.ExecutorVersionV2Canaveral} {
		t.Run(v.String(), func(t *testing.T) { testPromotionReachesTheBVN(t, v) })
	}
}

func testPromotionReachesTheBVN(t *testing.T, version protocol.ExecutorVersion) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	seed := record.NewKey("promotion-netsim", version.String())
	rootDir := t.TempDir()
	basePort := freeDevnetBase(t, 1)
	cfg := &Config{
		Network: "Promotion",
		Logging: &Logging{
			Format: "plain",
			Rules:  []*LoggingRule{{Level: promotionLogLevel}},
		},
		P2P: &P2P{Key: &PrivateKeySeed{Seed: seed}},
		Configurations: []Configuration{
			&NetSimConfiguration{
				Listen:     multiaddr.StringCast(fmt.Sprintf("/tcp/%d", basePort)),
				Bvns:       1,
				Validators: 1,
				Followers:  1,
				Globals: &network.GlobalValues{
					ExecutorVersion: version,
					Globals: &protocol.NetworkGlobals{
						MajorBlockSchedule: "0 0 1 1 *",
						// Rounds at a quarter second, so the 256 rounds to
						// activation take about a minute, not seven.
						BlockInterval: promotionBlockInterval,
					},
				},
			},
		},
	}
	cfg.file = filepath.Join(rootDir, "accumulate.toml")

	inst, err := New(ctx, cfg)
	require.NoError(t, err)
	inst.rootDir = rootDir
	require.NoError(t, inst.Start())
	t.Cleanup(inst.Stop)

	api := fmt.Sprintf("http://127.0.0.1:%d/v3", basePort+int(portAccAPI))
	client := jsonrpc.NewClient(api)
	c := apiv3.Querier2{Querier: client}

	// The keys netsim derives: the operator is the root P2P key, the
	// follower is BVN1's second node.
	keyFor := func(v ...any) []byte {
		k, err := (&NetSimConfiguration{}).generateKey(&Instance{logger: slog.Default(), context: ctx},
			&Config{P2P: &P2P{Key: &PrivateKeySeed{Seed: seed}}}, v...)
		require.NoError(t, err)
		return k
	}
	follower := keyFor(0, 1, "privVal")
	h := seed.Hash()
	operator := ed25519.NewKeyFromSeed(h[:])

	ledger := func(part string) *protocol.SystemLedger {
		l := new(protocol.SystemLedger)
		_, err := c.QueryAccountAs(ctx, protocol.PartitionUrl(part).JoinPath(protocol.Ledger), nil, &l)
		if err != nil {
			return nil
		}
		return l
	}
	definition := func(part string) *protocol.NetworkDefinition {
		acct := new(protocol.DataAccount)
		_, err := c.QueryAccountAs(ctx, protocol.PartitionUrl(part).JoinPath(protocol.Network), nil, &acct)
		if err != nil || acct.Entry == nil {
			return nil
		}
		// The legacy parse stores whatever version it reads; the error it
		// returns for a version that does not increase is no concern here.
		g := &network.GlobalValues{Network: new(protocol.NetworkDefinition)}
		_ = g.ParseNetworkLegacy(acct.Entry)
		if g.Network.NetworkName == "" {
			return nil
		}
		return g.Network
	}

	// Both partitions run.
	require.Eventually(t, func() bool {
		dn, bvn := ledger(protocol.Directory), ledger("BVN1")
		return dn != nil && bvn != nil && dn.Index > 5 && bvn.Index > 5
	}, 2*time.Minute, time.Second, "both partitions should commit blocks")

	genesis := definition(protocol.Directory)
	require.NotNil(t, genesis)
	require.False(t, activeOn(genesis, follower[32:], "BVN1"), "the follower must start inactive")
	require.Equal(t, genesis.Version, definition("BVN1").Version)

	// Promote the follower on BVN1 through the Directory.
	next := genesis.Copy()
	next.AddValidator(follower[32:], "BVN1", true)
	next.Version++
	entry := (&network.GlobalValues{Network: next, ExecutorVersion: version}).FormatNetwork()

	page := new(protocol.KeyPage)
	_, err = c.QueryAccountAs(ctx, protocol.DnUrl().JoinPath(protocol.Operators, "1"), nil, &page)
	require.NoError(t, err)
	env, err := build.Transaction().For(protocol.DnUrl(), protocol.Network).
		Body(&protocol.WriteData{Entry: entry, WriteToState: true}).
		SignWith(protocol.DnUrl(), protocol.Operators, "1").Version(page.Version).
		Timestamp(uint64(time.Now().UnixMicro())).PrivateKey(operator).Done()
	require.NoError(t, err)
	subs, err := client.Submit(ctx, env, apiv3.SubmitOptions{})
	require.NoError(t, err)
	for _, s := range subs {
		require.Truef(t, s.Success, "submit the promotion: %v", s.Message)
	}

	// The Directory executes it.
	require.Eventually(t, func() bool {
		d := definition(protocol.Directory)
		return d != nil && d.Version == next.Version
	}, time.Minute, 250*time.Millisecond, "the Directory should execute the promotion")

	// 1. The definition reaches the BVN.
	require.Eventuallyf(t, func() bool {
		d := definition("BVN1")
		return d != nil && d.Version == next.Version
	}, time.Minute, 250*time.Millisecond,
		"bvn1.acme/network should reach version %d (it is at %d)", next.Version, definition("BVN1").Version)
	require.True(t, activeOn(definition("BVN1"), follower[32:], "BVN1"),
		"the follower should be active on BVN1 in BVN1's definition")

	if !version.V2CanaveralEnabled() {
		return
	}

	// 2. The BVN records when the new committee takes over.
	bvn := ledger("BVN1")
	require.NotNil(t, bvn)
	require.NotZero(t, bvn.CommitteeActivationRound, "BVN1's ledger should record the activation round")
	require.Equal(t, genesis.Version, bvn.PreviousNetworkVersion)
	require.Len(t, bvn.PreviousValidators, 1, "the previous committee is the genesis validator alone")
	activation := bvn.CommitteeActivationRound

	// 3. The BVN commits past the activation round, which takes the promoted
	// validator's headers and votes.
	const past = 20
	var last uint64
	// Rounds are paced at half the block interval; allow twice that.
	deadline := time.Now().Add(time.Duration(activation-bvn.LeaderRound+past)*promotionBlockInterval + 2*time.Minute)
	for time.Now().Before(deadline) {
		if l := ledger("BVN1"); l != nil {
			last = l.LeaderRound
			if last > activation+past {
				return
			}
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("BVN1 stopped at leader round %d, short of %d: past round %d it needs the promoted validator", last, activation+past, activation)
}

// promotionLogLevel is the netsim log level; Info shows the committee changes.
var promotionLogLevel = slog.LevelError

const promotionBlockInterval = 500 * time.Millisecond

func activeOn(def *protocol.NetworkDefinition, key []byte, part string) bool {
	if def == nil {
		return false
	}
	for _, v := range def.Validators {
		if string(v.PublicKey) == string(key) {
			return v.IsActiveOn(part)
		}
	}
	return false
}
