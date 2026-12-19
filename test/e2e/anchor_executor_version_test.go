// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// Once the network turns on KourouPatch1, the anchor a partition sends records
// the executor version its block ran under, so a receiver can tie a version to
// each anchored block. Until then, including under v2-kourou as Kermit ran it,
// the anchor is unchanged, so blocks executed before the patch replay as they
// did. The genesis block records none.
func TestAnchorRecordsExecutorVersion(t *testing.T) {
	for _, c := range []struct {
		Version ExecutorVersion
		Patch   uint64
		Want    ExecutorVersion
	}{
		{ExecutorVersionV2Kourou, network.KourouPatch1, ExecutorVersionV2Kourou},
		{ExecutorVersionV2Kourou, 0, 0},
		{ExecutorVersionV2Jiuquan, 0, 0},
	} {
		t.Run(fmt.Sprintf("%v/patch-%d", c.Version, c.Patch), func(t *testing.T) {
			var mu sync.Mutex
			seen := map[string][]ExecutorVersion{}
			capture := func(_ context.Context, env *messaging.Envelope) (bool, error) {
				for _, msg := range env.Messages {
					blk, ok := msg.(*messaging.BlockAnchor)
					if !ok {
						continue
					}
					seq, ok := blk.Anchor.(*messaging.SequencedMessage)
					if !ok {
						continue
					}
					txn, ok := seq.Message.(*messaging.TransactionMessage)
					if !ok {
						continue
					}
					body, ok := txn.Transaction.Body.(AnchorBody)
					if !ok {
						continue
					}
					// Genesis runs before the globals are loaded, so its
					// anchor records no version
					if body.GetPartitionAnchor().MinorBlockIndex <= 1 {
						continue
					}
					mu.Lock()
					src := seq.Source.String()
					seen[src] = append(seen[src], body.GetPartitionAnchor().ExecutorVersion)
					mu.Unlock()
				}
				return true, nil
			}

			values := new(core.GlobalValues)
			values.ExecutorVersion = c.Version
			values.Globals = &NetworkGlobals{KourouPatch: c.Patch}
			sim := NewSim(t,
				simulator.SimpleNetwork(t.Name(), 1, 1),
				simulator.GenesisWith(GenesisTime, values),
				simulator.CaptureDispatchedMessages(capture),
			)
			sim.StepN(10)

			mu.Lock()
			defer mu.Unlock()
			for _, part := range []string{Directory, "BVN0"} {
				versions := seen[PartitionUrl(part).String()]
				require.NotEmpty(t, versions, "%s sent no anchors", part)
				for _, v := range versions {
					require.Equal(t, c.Want, v, "%s %v", part, versions)
				}
			}
		})
	}
}
