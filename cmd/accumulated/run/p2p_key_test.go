// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package run

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tmed25519 "github.com/cometbft/cometbft/crypto/ed25519"
	tmp2p "github.com/cometbft/cometbft/p2p"
	"github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
)

// A configuration with no p2p.key must not start under a new, random peer ID
// each time (#4490). A node whose CometBFT node key file exists uses it; a
// follower without one is given a key, written into its file, so every start
// after the first has the same identity; a validator without one refuses.
func TestMissingP2PKey(t *testing.T) {
	write := func(t *testing.T, c Configuration) (string, []byte) {
		file := filepath.Join(t.TempDir(), "accumulate.toml")
		cfg := &Config{Network: "KeyTest", Configurations: []Configuration{c}}
		require.NoError(t, cfg.SaveTo(file))
		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NotContains(t, string(b), "[p2p.key]")
		return file, b
	}
	start := func(t *testing.T, file string) (*Instance, *Config, error) {
		cfg := new(Config)
		require.NoError(t, cfg.LoadFrom(file))
		inst, err := New(context.Background(), cfg)
		return inst, cfg, err
	}
	// nodeKeyFile writes a CometBFT node_key.json at dir/rel and returns
	// its public key.
	nodeKeyFile := func(t *testing.T, dir, rel string) ed25519.PublicKey {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		nk := &tmp2p.NodeKey{PrivKey: tmed25519.GenPrivKey()}
		require.NoError(t, nk.SaveAs(path))
		return ed25519.PublicKey(nk.PubKey().Bytes())
	}
	// malformedNodeKeyFile writes a node_key.json shaped like the ones on
	// the mainnet followers: a valid seed followed by some other key's public
	// key.
	malformedNodeKeyFile := func(t *testing.T, dir, rel string) {
		path := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		sk := tmed25519.GenPrivKey()
		other := tmed25519.GenPrivKey()
		bad := make(tmed25519.PrivKey, len(sk))
		copy(bad, sk[:32])
		copy(bad[32:], other[32:])
		require.NoError(t, (&tmp2p.NodeKey{PrivKey: bad}).SaveAs(path))
	}
	pubKey := func(t *testing.T, inst *Instance, cfg *Config) []byte {
		key, err := getPrivateKey(cfg.P2P.Key, inst)
		require.NoError(t, err)
		return key[32:]
	}

	t.Run("Follower", func(t *testing.T) {
		file, orig := write(t, &FollowerConfiguration{Mode: CoreValidatorModeDN, Listen: multiaddr.StringCast("/tcp/16591")})

		first, cfg, err := start(t, file)
		require.NoError(t, err)
		key, ok := cfg.P2P.Key.(*RawPrivateKey)
		require.True(t, ok, "the follower's key is %T", cfg.P2P.Key)

		// The key is in the file, and what the operator wrote is kept.
		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(b), string(orig)), "the configuration was rewritten, not added to")
		require.Contains(t, string(b), key.Address)

		second, cfg, err := start(t, file)
		require.NoError(t, err)
		require.Equal(t, key.Address, cfg.P2P.Key.(*RawPrivateKey).Address)
		require.Equal(t, first.id, second.id, "the second start has a different identity")
	})

	// A mainnet follower: initialized with a CometBFT node key and a TOML file
	// that names none. It must keep that node key's identity, start after
	// start, and leave the file alone.
	t.Run("Follower with node_key.json", func(t *testing.T) {
		for _, mode := range []CoreValidatorMode{CoreValidatorModeDual, CoreValidatorModeDN, CoreValidatorModeBVN} {
			t.Run(mode.String(), func(t *testing.T) {
				file, orig := write(t, &FollowerConfiguration{Mode: mode, Listen: multiaddr.StringCast("/tcp/16591")})
				want := nodeKeyFile(t, filepath.Dir(file), cometNodeKeyPath(mode))

				first, cfg, err := start(t, file)
				require.NoError(t, err)
				require.IsType(t, &CometNodeKeyFile{}, cfg.P2P.Key)
				require.Equal(t, []byte(want), pubKey(t, first, cfg), "the follower does not use its node key file")

				second, cfg, err := start(t, file)
				require.NoError(t, err)
				require.Equal(t, []byte(want), pubKey(t, second, cfg))
				require.Equal(t, first.id, second.id, "the second start has a different identity")

				b, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, orig, b, "the configuration was changed")
			})
		}
	})

	// A malformed node key file is not used: the follower is given a key,
	// appended once, and keeps it.
	t.Run("Follower with malformed node_key.json", func(t *testing.T) {
		file, orig := write(t, &FollowerConfiguration{Mode: CoreValidatorModeDual, Listen: multiaddr.StringCast("/tcp/16591")})
		malformedNodeKeyFile(t, filepath.Dir(file), cometNodeKeyPath(CoreValidatorModeDual))

		first, cfg, err := start(t, file)
		require.NoError(t, err)
		key, ok := cfg.P2P.Key.(*RawPrivateKey)
		require.True(t, ok, "the follower's key is %T", cfg.P2P.Key)

		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(b), string(orig)), "the configuration was rewritten, not added to")
		require.Equal(t, 1, strings.Count(string(b), "[p2p.key]"))

		second, cfg, err := start(t, file)
		require.NoError(t, err)
		require.Equal(t, key.Address, cfg.P2P.Key.(*RawPrivateKey).Address)
		require.Equal(t, first.id, second.id, "the second start has a different identity")

		b2, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, b, b2, "the second start changed the configuration")
	})

	t.Run("Validator with malformed node_key.json", func(t *testing.T) {
		file, orig := write(t, &CoreValidatorConfiguration{Mode: CoreValidatorModeDN, Listen: multiaddr.StringCast("/tcp/16591")})
		malformedNodeKeyFile(t, filepath.Dir(file), cometNodeKeyPath(CoreValidatorModeDN))

		_, _, err := start(t, file)
		require.Error(t, err)
		require.Contains(t, err.Error(), "p2p.key")

		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, orig, b, "a refused start changed the configuration")
	})

	// An explicitly configured malformed key file is an error naming the
	// file, not a node that hangs at startup.
	t.Run("Explicit malformed cometNodeKeyFile", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "accumulate.toml")
		malformedNodeKeyFile(t, dir, "bad_key.json")
		cfg := &Config{
			Network:        "KeyTest",
			P2P:            &P2P{Key: &CometNodeKeyFile{Path: "bad_key.json"}},
			Configurations: []Configuration{&FollowerConfiguration{Mode: CoreValidatorModeDN, Listen: multiaddr.StringCast("/tcp/16591")}},
		}
		require.NoError(t, cfg.SaveTo(file))

		_, _, err := start(t, file)
		require.Error(t, err)
		require.Contains(t, err.Error(), "bad_key.json")
		require.Contains(t, err.Error(), "public half does not match its seed")
	})

	t.Run("Validator", func(t *testing.T) {
		file, orig := write(t, &CoreValidatorConfiguration{Mode: CoreValidatorModeDN, Listen: multiaddr.StringCast("/tcp/16591")})

		_, _, err := start(t, file)
		require.Error(t, err)
		require.Contains(t, err.Error(), "p2p.key")

		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, orig, b, "a refused start changed the configuration")
	})

	t.Run("Validator with node_key.json", func(t *testing.T) {
		file, orig := write(t, &CoreValidatorConfiguration{Mode: CoreValidatorModeDN, Listen: multiaddr.StringCast("/tcp/16591")})
		want := nodeKeyFile(t, filepath.Dir(file), cometNodeKeyPath(CoreValidatorModeDN))

		inst, cfg, err := start(t, file)
		require.NoError(t, err)
		require.Equal(t, []byte(want), pubKey(t, inst, cfg))

		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, orig, b, "the configuration was changed")
	})

	// An explicit key is the operator's choice, including a transient one.
	t.Run("Explicit transient", func(t *testing.T) {
		file, _ := write(t, &FollowerConfiguration{Mode: CoreValidatorModeDN, Listen: multiaddr.StringCast("/tcp/16591")})
		f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString("\n[p2p.key]\ntype = \"transient\"\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		_, cfg, err := start(t, file)
		require.NoError(t, err)
		require.IsType(t, &TransientPrivateKey{}, cfg.P2P.Key)
	})
}
