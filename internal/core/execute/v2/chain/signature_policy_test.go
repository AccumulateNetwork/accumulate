// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package chain

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/execute"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// AIP-058 section 3.3 and 8: a Block Validator Network applies a
// SetSignaturePolicy distributed by the Directory Network as a network account
// update whatever its own executor version, and checks rules 1, 3 and 5 again.
func TestSetSignaturePolicyNetworkUpdate(t *testing.T) {
	E, M := protocol.SignatureFamilyEd25519, protocol.SignatureFamilyMLDSA
	bookUrl := protocol.PartitionUrl("BVN0").JoinPath(protocol.Operators)

	run := func(t *testing.T, version protocol.ExecutorVersion, internal bool, pageIndex uint64, op *protocol.SetSignaturePolicyKeyPageOperation) (*protocol.KeyBook, error) {
		db := database.OpenInMemory(nil)
		batch := db.Begin(true)
		defer batch.Discard()

		book := &protocol.KeyBook{Url: bookUrl, BookType: protocol.BookTypeOperator, PageCount: 2}
		book.AddAuthority(bookUrl)
		require.NoError(t, batch.Account(book.Url).Main().Put(book))
		var page *protocol.KeyPage
		for i := uint64(1); i <= 2; i++ {
			h := sha256.Sum256([]byte{byte(i)})
			p := &protocol.KeyPage{Url: protocol.FormatKeyPageUrl(bookUrl, i-1), AcceptThreshold: 1, Version: 1}
			p.AddKeySpec(&protocol.KeySpec{PublicKeyHash: h[:]})
			require.NoError(t, batch.Account(p.Url).Main().Put(p))
			if i == pageIndex {
				page = p
			}
		}

		txn := &protocol.Transaction{
			Header: protocol.TransactionHeader{Principal: page.Url},
			Body:   &protocol.UpdateKeyPage{Operation: []protocol.KeyPageOperation{op}},
		}
		globals := core.NewGlobals(nil)
		globals.ExecutorVersion = version
		st := NewStateManager(execute.DescribeShim{NetworkType: protocol.PartitionTypeBlockValidator, PartitionId: "BVN0"}, globals, nil, batch.Begin(true), page, txn, nil)
		defer st.Discard()

		_, err := UpdateKeyPage{}.Execute(st, &Delivery{Transaction: txn, Internal: internal})
		if err != nil {
			return nil, err
		}
		_, err = st.Commit()
		require.NoError(t, err)

		var out *protocol.KeyBook
		require.NoError(t, batch.Account(bookUrl).Main().GetAs(&out))
		return out, nil
	}

	policy := &protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{E, M}, Required: []protocol.SignatureFamily{M}}

	t.Run("Applied before V2Wallops", func(t *testing.T) {
		book, err := run(t, protocol.ExecutorVersionV2Starbase, true, 1, policy)
		require.NoError(t, err)
		require.Equal(t, policy.Accepted, book.AcceptedFamilies)
		require.Equal(t, policy.Required, book.RequiredFamilies)
	})

	t.Run("Applied without a local vote at V2Wallops", func(t *testing.T) {
		book, err := run(t, protocol.ExecutorVersionV2Wallops, true, 1, policy)
		require.NoError(t, err)
		require.Equal(t, policy.Accepted, book.AcceptedFamilies)
	})

	t.Run("Submitted before V2Wallops", func(t *testing.T) {
		_, err := run(t, protocol.ExecutorVersionV2Starbase, false, 1, policy)
		require.ErrorContains(t, err, "invalid operation: setSignaturePolicy")
	})

	t.Run("Rule 1", func(t *testing.T) {
		_, err := run(t, protocol.ExecutorVersionV2Starbase, true, 2, policy)
		require.ErrorContains(t, err, "can only be applied by page 1")
	})

	t.Run("Rule 3", func(t *testing.T) {
		_, err := run(t, protocol.ExecutorVersionV2Starbase, true, 1, &protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{M, E}})
		require.ErrorContains(t, err, "ascending")
	})

	t.Run("Rule 5", func(t *testing.T) {
		_, err := run(t, protocol.ExecutorVersionV2Starbase, true, 1, &protocol.SetSignaturePolicyKeyPageOperation{Accepted: []protocol.SignatureFamily{M}, Required: []protocol.SignatureFamily{E}})
		require.ErrorContains(t, err, "not a subset")
	})

	t.Run("Rule 4 is not checked", func(t *testing.T) {
		defer DisableSignatureFamilyForTest(M)()
		book, err := run(t, protocol.ExecutorVersionV2Wallops, true, 1, policy)
		require.NoError(t, err)
		require.Equal(t, policy.Accepted, book.AcceptedFamilies)
	})
}
