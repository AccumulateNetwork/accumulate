// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package e2e

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	. "gitlab.com/accumulatenetwork/accumulate/protocol"
	. "gitlab.com/accumulatenetwork/accumulate/test/harness"
	"gitlab.com/accumulatenetwork/accumulate/test/simulator"
)

// Once the network turns on KourouPatch1, each root index chain entry records
// the executor version its block ran under, so the version can be proven for
// any block after the system ledger has moved on. Until then, including under
// v2-kourou as Kermit ran it, the entry is unchanged, so blocks executed before
// the patch replay as they did.
func TestRootIndexEntryRecordsExecutorVersion(t *testing.T) {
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
			values := new(core.GlobalValues)
			values.ExecutorVersion = c.Version
			values.Globals = &NetworkGlobals{KourouPatch: c.Patch}
			sim := NewSim(t,
				simulator.SimpleNetwork(t.Name(), 1, 1),
				simulator.GenesisWith(GenesisTime, values),
			)
			sim.StepN(5)

			for _, part := range []string{Directory, "BVN0"} {
				var entry *IndexEntry
				err := sim.Database(part).View(func(batch *database.Batch) error {
					var err error
					entry, err = indexing.LoadIndexEntryFromEnd(batch.Account(PartitionUrl(part).JoinPath(Ledger)).RootChain().Index(), 1)
					return err
				})
				require.NoError(t, err)
				require.NotZero(t, entry.BlockIndex)
				require.Equal(t, c.Want, entry.ExecutorVersion, part)
			}
		})
	}
}
