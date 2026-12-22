// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package run

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/address"
)

// newLogCapture returns an instance whose logger writes every level to buf.
func newLogCapture(buf *bytes.Buffer) *Instance {
	h := slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	return &Instance{logger: slog.New(h)}
}

func requireNoSecret(t *testing.T, logs, secret string, sk []byte) {
	t.Helper()
	require.NotContains(t, logs, secret, "the private key address was logged")
	require.NotContains(t, strings.ToLower(logs), hex.EncodeToString(sk[:32]), "the private key seed was logged as hex")
	require.NotRegexp(t, `AS1[1-9A-HJ-NP-Za-km-z]{20,}`, logs, "something that looks like a private key address was logged")
}

// TestRawPrivateKeyNotLogged verifies loading a raw key never logs the key
// itself: for a raw key, the address is the private key (#4494).
func TestRawPrivateKeyNotLogged(t *testing.T) {
	sk := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	addr := address.FromED25519PrivateKey(sk)
	secret := addr.String()
	require.True(t, strings.HasPrefix(secret, "AS1"))

	t.Run("get", func(t *testing.T) {
		var buf bytes.Buffer
		inst := newLogCapture(&buf)
		got, err := (&RawPrivateKey{Address: secret}).get(inst)
		require.NoError(t, err)
		b, _ := got.GetPrivateKey()
		require.Equal(t, []byte(sk), b)

		logs := buf.String()
		requireNoSecret(t, logs, secret, sk)

		// The public key hash is logged so operators can still tell which
		// key was loaded
		require.Contains(t, logs, addr.PublicKey.String())
	})

	t.Run("invalid", func(t *testing.T) {
		// Corrupt the checksum: still secret material, must not be echoed
		c := byte('2')
		if secret[10] == c {
			c = '3'
		}
		bad := secret[:10] + string(c) + secret[11:]
		require.NotEqual(t, secret, bad)

		var buf bytes.Buffer
		inst := newLogCapture(&buf)
		_, err := (&RawPrivateKey{Address: bad}).get(inst)
		require.Error(t, err)

		logs := buf.String()
		require.NotContains(t, logs, bad)
		require.NotContains(t, err.Error(), bad)
		requireNoSecret(t, logs, secret, sk)
	})

	t.Run("P2P node key", func(t *testing.T) {
		var buf bytes.Buffer
		inst := newLogCapture(&buf)
		inst.config = &Config{P2P: &P2P{Key: &RawPrivateKey{Address: secret}}}
		_, err := convertNodeKey(inst)
		require.NoError(t, err)
		requireNoSecret(t, buf.String(), secret, sk)
	})

	t.Run("slog value", func(t *testing.T) {
		// A private key handed straight to a structured logger is redacted
		var buf bytes.Buffer
		inst := newLogCapture(&buf)
		inst.logger.Info("key", "key", addr, "any", slog.AnyValue(addr))
		requireNoSecret(t, buf.String(), secret, sk)
		require.Contains(t, buf.String(), addr.PublicKey.String())
	})
}
