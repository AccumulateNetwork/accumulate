// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute/internal"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A network update, a major block notice and a version report are accepted
// only from the partition allowed to send them, once the network turns on
// KourouPatch1. Until then, including under v2-kourou as Kermit ran it, the
// sender is not checked.
func TestSyntheticNetworkMessageSource(t *testing.T) {
	type rules struct {
		version protocol.ExecutorVersion
		patch   uint64
	}
	patched := rules{protocol.ExecutorVersionV2Kourou, network.KourouPatch1}
	kourou := rules{protocol.ExecutorVersionV2Kourou, 0}
	jiuquan := rules{protocol.ExecutorVersionV2Jiuquan, 0}

	newCtx := func(r rules, self string, wrap func(messaging.Message) messaging.Message, msg messaging.Message) *MessageContext {
		globals := new(Globals)
		globals.Active.ExecutorVersion = r.version
		globals.Active.Globals = &protocol.NetworkGlobals{KourouPatch: r.patch}
		globals.Active.Network = &protocol.NetworkDefinition{
			Partitions: []*protocol.PartitionInfo{
				{ID: protocol.Directory, Type: protocol.PartitionTypeDirectory},
				{ID: "BVN1", Type: protocol.PartitionTypeBlockValidator},
				{ID: "BVN2", Type: protocol.PartitionTypeBlockValidator},
			},
		}
		x := &Executor{globals: globals}
		x.Describe = execute.DescribeShim{PartitionId: self}
		root := &MessageContext{bundle: &bundle{Block: &Block{Executor: x}}, message: &messaging.SyntheticMessage{}}
		outer := wrap(msg)
		ctx := root.childWith(outer)
		if outer != msg {
			ctx = ctx.childWith(msg)
		}
		return ctx
	}
	from := func(source string) func(messaging.Message) messaging.Message {
		return func(m messaging.Message) messaging.Message {
			return &messaging.SequencedMessage{Message: m, Source: protocol.PartitionUrl(source), Number: 1}
		}
	}
	local := func(m messaging.Message) messaging.Message { return &internal.PseudoSynthetic{Message: m} }

	check := map[string]struct {
		msg func() messaging.Message
		run func(*MessageContext) error
	}{
		"NetworkUpdate": {
			func() messaging.Message { return new(messaging.NetworkUpdate) },
			func(c *MessageContext) error {
				return NetworkUpdate{}.check(nil, c, c.message.(*messaging.NetworkUpdate))
			},
		},
		"MakeMajorBlock": {
			func() messaging.Message { return new(messaging.MakeMajorBlock) },
			func(c *MessageContext) error { _, err := MakeMajorBlock{}.check(c); return err },
		},
	}

	for name, c := range check {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, c.run(newCtx(patched, "BVN1", from(protocol.Directory), c.msg())), "from the directory")
			require.NoError(t, c.run(newCtx(patched, protocol.Directory, local, c.msg())), "produced by the directory for itself")

			err := c.run(newCtx(patched, "BVN1", from("BVN2"), c.msg()))
			require.ErrorIs(t, err, errors.Unauthorized, "from a BVN")
			err = c.run(newCtx(patched, "BVN1", local, c.msg()))
			require.ErrorIs(t, err, errors.Unauthorized, "produced by a BVN for itself")

			require.NoError(t, c.run(newCtx(kourou, "BVN1", from("BVN2"), c.msg())), "from a BVN under v2-kourou without the patch")
			require.NoError(t, c.run(newCtx(kourou, "BVN1", local, c.msg())), "produced by a BVN under v2-kourou without the patch")
			require.NoError(t, c.run(newCtx(jiuquan, "BVN1", from("BVN2"), c.msg())), "from a BVN before v2-kourou")
		})
	}

	t.Run("DidUpdateExecutorVersion", func(t *testing.T) {
		run := func(r rules, source, named string) error {
			msg := &messaging.DidUpdateExecutorVersion{Partition: named, Version: protocol.ExecutorVersionV2Kourou}
			return DidUpdateExecutorVersion{}.check(newCtx(r, protocol.Directory, from(source), msg), msg)
		}
		require.NoError(t, run(patched, "BVN1", "BVN1"), "a BVN reports itself")
		require.NoError(t, run(patched, "bvn1", "BVN1"), "names compare without case")
		require.ErrorIs(t, run(patched, "BVN2", "BVN1"), errors.Unauthorized, "a BVN reports another")
		require.ErrorIs(t, run(patched, protocol.Directory, "BVN1"), errors.Unauthorized, "the directory reports a BVN")
		require.NoError(t, run(kourou, "BVN2", "BVN1"), "a BVN reports another under v2-kourou without the patch")
		require.NoError(t, run(jiuquan, "BVN2", "BVN1"), "a BVN reports another before v2-kourou")
	})
}
