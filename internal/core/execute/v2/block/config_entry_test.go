// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/encoding"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func TestCheckConfigEntry(t *testing.T) {
	g := core.NewGlobals(nil)
	g.Network = &protocol.NetworkDefinition{
		NetworkName: "Test",
		Version:     1,
		Partitions:  []*protocol.PartitionInfo{{ID: "BVN1", Type: protocol.PartitionTypeBlockValidator}},
		Validators: []*protocol.ValidatorInfo{{
			PublicKey:     make([]byte, 32),
			PublicKeyHash: [32]byte{1},
			Operator:      protocol.AccountUrl("operator"),
			Partitions:    []*protocol.ValidatorPartitionInfo{{ID: "BVN1", Active: true}},
		}},
	}
	g.Routing = &protocol.RoutingTable{Routes: []protocol.Route{{Length: 1, Value: 0, Partition: "BVN1"}}}

	values := map[string]encoding.BinaryValue{
		protocol.Oracle:  g.Oracle,
		protocol.Globals: g.Globals,
		protocol.Network: g.Network,
		protocol.Routing: g.Routing,
	}
	for name, v := range values {
		t.Run(name, func(t *testing.T) {
			b, err := v.MarshalBinary()
			require.NoError(t, err)

			require.NoError(t, checkConfigEntry(name, &protocol.DoubleHashDataEntry{Data: [][]byte{b}}), "canonical")
			require.Error(t, checkConfigEntry(name, &protocol.FactomDataEntryWrapper{FactomDataEntry: protocol.FactomDataEntry{Data: b}}), "factom")
			require.Error(t, checkConfigEntry(name, &protocol.DoubleHashDataEntry{Data: [][]byte{b, b}}), "two records")
			require.Error(t, checkConfigEntry(name, &protocol.DoubleHashDataEntry{Data: [][]byte{append(b, 0x7f, 0x01)}}), "an unknown field")
		})
	}
}
