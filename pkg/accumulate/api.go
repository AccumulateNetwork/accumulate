// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package accumulate

import (
	stdurl "net/url"
	"strings"

	"github.com/multiformats/go-multiaddr"
)

var BootstrapServers = func() []multiaddr.Multiaddr {
	s := []string{
		// Moved 2026-12-01 to server2 (206.191.154.165), on port 16400, under
		// a key generated on that host. Both earlier identities are retired:
		//   - 12D3KooWGJTh4aeF7bFnwo9sAYRujCkuVU1Cq8wNeTNGpFgZgXdg, disclosed
		//     and rotated 2026-08-17;
		//   - 12D3KooWQaWn1L63nJUxfidDomh6W6o1jXJ1VHykzEEdKASSbURr, retired
		//     2026-12-01 (#4654). Never list it again.
		//
		// libp2p authenticates the peer ID below, not the hostname, so moving
		// the host is a DNS change but rotating the key is a release.
		"/dns/bootstrap.accumulatenetwork.io/tcp/16400/p2p/12D3KooWQEZ2Mwz5E6eki2RVsQFQuTdKMy1XGVtLZtV2ZaL38pXo",
	}
	addrs := make([]multiaddr.Multiaddr, len(s))
	for i, s := range s {
		addr, err := multiaddr.NewMultiaddr(s)
		if err != nil {
			panic(err)
		}
		addrs[i] = addr
	}
	return addrs
}()

const MainNetEndpoint = "https://mainnet.accumulatenetwork.io"
const KermitEndpoint = "https://kermit.accumulatenetwork.io"
const FozzieEndpoint = "https://fozzie.accumulatenetwork.io"

var WellKnownNetworks = map[string]string{
	"mainnet": MainNetEndpoint,
	"kermit":  KermitEndpoint,
	"fozzie":  FozzieEndpoint,

	"testnet": "https://kermit.accumulatenetwork.io",
	"local":   "http://127.0.1.1:26660",
}

func ResolveWellKnownEndpoint(name string, version string) string {
	addr, ok := WellKnownNetworks[strings.ToLower(name)]
	if !ok {
		addr = name
	}

	u, err := stdurl.Parse(addr)
	if err != nil {
		return addr
	}
	if u.Path == "" {
		addr += "/"
	}
	version = strings.TrimPrefix(version, "/")
	return addr + version
}
