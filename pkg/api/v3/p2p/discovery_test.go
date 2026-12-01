// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/discovery/routing"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
)

// A node whose key's public half is not its seed's public key (the mainnet
// followers' node_key.json files, #4490) has every publish refused with
// "invalid signature". The publisher used to return on the first failure,
// and every later send (advertizeNewService during startup) blocked forever.
// It must log the failure and keep draining.
func TestServiceDiscoveryPublishFailureDoesNotBlockSenders(t *testing.T) {
	_, sk, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	other, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	bad := make([]byte, ed25519.PrivateKeySize)
	copy(bad, sk[:ed25519.SeedSize])
	copy(bad[ed25519.SeedSize:], other)
	key, err := crypto.UnmarshalEd25519PrivateKey(bad)
	require.NoError(t, err)

	h, err := libp2p.New(libp2p.Identity(key), libp2p.NoListenAddrs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	send, _, err := startServiceDiscovery(ctx, h)
	require.NoError(t, err)

	for i := 0; i < 3; i++ {
		select {
		case send <- &serviceRegisteredEvent{PeerID: h.ID(), Network: "Test", Address: api.ServiceTypeNode.Address()}:
		case <-time.After(5 * time.Second):
			t.Fatalf("send %d blocked: the publisher stopped after a failed publish", i)
		}
	}
}

// advertizeNewService must return when the node stops, even when nothing
// reads its events.
func TestAdvertizeNewServiceStopsWithContext(t *testing.T) {
	h, err := libp2p.New(libp2p.NoListenAddrs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	m := &peerManager{
		context:   ctx,
		host:      h,
		routing:   routing.NewRoutingDiscovery(nopRouter{}),
		sendEvent: make(chan event), // never read
		broadcast: make(chan struct{}, 1),
	}

	done := make(chan error, 1)
	go func() { done <- m.advertizeNewService(api.ServiceTypeNode.Address()) }()

	select {
	case <-done:
		t.Fatal("advertizeNewService returned while its event was undelivered")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("advertizeNewService still blocked after the context was cancelled")
	}
}

type nopRouter struct{}

func (nopRouter) Provide(context.Context, cid.Cid, bool) error { return nil }
func (nopRouter) FindProvidersAsync(context.Context, cid.Cid, int) <-chan peer.AddrInfo {
	ch := make(chan peer.AddrInfo)
	close(ch)
	return ch
}
