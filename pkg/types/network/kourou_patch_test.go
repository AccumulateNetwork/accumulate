// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package network_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/network"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

func TestKourouPatchEnabled(t *testing.T) {
	g := func(v protocol.ExecutorVersion, patch uint64) *network.GlobalValues {
		return &network.GlobalValues{ExecutorVersion: v, Globals: &protocol.NetworkGlobals{KourouPatch: patch}}
	}

	require.False(t, g(protocol.ExecutorVersionV2Jiuquan, 1).KourouPatchEnabled(1), "before v2-kourou")
	require.False(t, g(protocol.ExecutorVersionV2Kourou, 0).KourouPatchEnabled(1), "v2-kourou as released")
	require.True(t, g(protocol.ExecutorVersionV2Kourou, 1).KourouPatchEnabled(1), "v2-kourou with the level on")
	require.False(t, g(protocol.ExecutorVersionV2Kourou, 1).KourouPatchEnabled(2), "a higher level stays off")
	require.True(t, g(protocol.ExecutorVersionV2Kourou+1, 0).KourouPatchEnabled(1), "a later version includes it")
	require.False(t, (&network.GlobalValues{ExecutorVersion: protocol.ExecutorVersionV2Kourou}).KourouPatchEnabled(1), "no globals")
}

func TestKourouPatchEncoding(t *testing.T) {
	// Zero is not encoded, so globals written before the field existed keep
	// their bytes, and a level is
	before := &protocol.NetworkGlobals{MajorBlockSchedule: "0 */12 * * *"}
	b1, err := before.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, append([]byte{}, b1...), func() []byte {
		b, err := (&protocol.NetworkGlobals{MajorBlockSchedule: "0 */12 * * *", KourouPatch: 0}).MarshalBinary()
		require.NoError(t, err)
		return b
	}())

	// A level round-trips
	before.KourouPatch = network.KourouPatch1
	b3, err := before.MarshalBinary()
	require.NoError(t, err)
	require.Greater(t, len(b3), len(b1), "a level is encoded")
	after := new(protocol.NetworkGlobals)
	require.NoError(t, after.UnmarshalBinary(b3))
	require.Equal(t, uint64(network.KourouPatch1), after.KourouPatch)
}

func TestCheckKourouPatchKept(t *testing.T) {
	g := func(patch uint64) *protocol.NetworkGlobals { return &protocol.NetworkGlobals{KourouPatch: patch} }
	require.NoError(t, network.CheckKourouPatchKept(g(0), g(0)), "off stays off")
	require.NoError(t, network.CheckKourouPatchKept(g(0), g(1)), "turning it on")
	require.NoError(t, network.CheckKourouPatchKept(g(1), g(1)), "kept")
	require.NoError(t, network.CheckKourouPatchKept(g(1), g(2)), "raised")
	require.NoError(t, network.CheckKourouPatchKept(nil, g(0)), "no previous globals")
	require.Error(t, network.CheckKourouPatchKept(g(2), g(1)), "lowered")
	require.Error(t, network.CheckKourouPatchKept(g(1), g(0)), "left out")
	require.Error(t, network.CheckKourouPatchKept(g(1), nil), "no new globals")
}
