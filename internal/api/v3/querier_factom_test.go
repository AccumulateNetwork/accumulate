// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api

import (
	"context"
	"testing"

	"encoding/json"
	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/core/bootstrap/nodestate"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// The Factom token transactions conversion indexes under a lite token
// account are served by index, by range and by Factom transaction ID, and
// an account with none answers an empty range (#4664). The account need not
// exist.
func TestFactomTokenQuery(t *testing.T) {
	db := database.OpenInMemory(nil)
	q := api.Querier2{Querier: NewQuerier(QuerierParams{NodeState: nodestate.Always{}, Database: db, Partition: "Test"})}
	ctx := context.Background()

	u, err := protocol.LiteTokenAddressFromHash(make([]byte, 32), protocol.ACME)
	require.NoError(t, err)
	var txs []*protocol.FactomTokenTransaction
	b := db.Begin(true)
	for i := 0; i < 5; i++ {
		tx := &protocol.FactomTokenTransaction{
			TxID:        [32]byte{byte(i + 1)},
			Transaction: []byte{byte(i)},
			Inclusions:  []*protocol.FactomBlockInclusion{{DirectoryBlockHeight: uint64(i)}},
			Outputs:     []*protocol.FactomTokenAmount{{Address: "FA...", Account: u, Amount: uint64(i)}},
		}
		txs = append(txs, tx)
		require.NoError(t, b.FactomTransaction(tx.TxID).Main().Put(tx))
		require.NoError(t, b.Account(u).FactomTokens().Put(tx.TxID))
	}
	require.NoError(t, b.Commit())

	r, err := q.QueryFactomToken(ctx, u, &api.FactomTokenQuery{Index: ptrTo[uint64](3)})
	require.NoError(t, err)
	require.True(t, r.Value.Equal(txs[3]))
	require.Equal(t, uint64(3), *r.Index)
	require.Equal(t, u.String(), r.Account.String())

	r, err = q.QueryFactomToken(ctx, u, &api.FactomTokenQuery{TxID: txs[1].TxID[:]})
	require.NoError(t, err)
	require.True(t, r.Value.Equal(txs[1]))
	require.Nil(t, r.Index)

	rr, err := q.QueryFactomTokens(ctx, u, &api.FactomTokenQuery{Range: &api.RangeOptions{Start: 1, Count: ptrTo[uint64](3)}})
	require.NoError(t, err)
	require.Equal(t, uint64(5), rr.Total)
	require.Len(t, rr.Records, 3)
	for i, r := range rr.Records {
		require.True(t, r.Value.Equal(txs[1+i]))
	}

	// The record survives the wire, as a client reads it
	bin, err := rr.MarshalBinary()
	require.NoError(t, err)
	rr2 := new(api.RecordRange[*api.FactomTokenRecord])
	require.NoError(t, rr2.UnmarshalBinary(bin))
	require.True(t, rr2.Equal(rr))
	js, err := json.Marshal(r)
	require.NoError(t, err)
	require.Contains(t, string(js), `"recordType":"factomToken"`)

	// No query fields is the first page
	rr, err = q.QueryFactomTokens(ctx, u, nil)
	require.NoError(t, err)
	require.Len(t, rr.Records, 5)

	// An account with none
	other, err := protocol.LiteTokenAddressFromHash(append([]byte{1}, make([]byte, 31)...), protocol.ACME)
	require.NoError(t, err)
	rr, err = q.QueryFactomTokens(ctx, other, nil)
	require.NoError(t, err)
	require.Zero(t, rr.Total)

	// Mutually exclusive fields are refused
	_, err = q.QueryFactomToken(ctx, u, &api.FactomTokenQuery{Index: ptrTo[uint64](0), TxID: txs[0].TxID[:]})
	require.Error(t, err)
}

func ptrTo[T any](v T) *T { return &v }
