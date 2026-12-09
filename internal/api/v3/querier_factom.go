// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api

import (
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// queryFactomTokens answers a FactomTokenQuery: the Factom factoid
// transactions conversion indexed under the lite token account that is the
// scope (#4664). A node whose store was not converted with them holds none,
// and answers an empty range. The account itself need not exist: an address
// Factom paid and emptied may have been converted to no account.
func (s *Querier) queryFactomTokens(batch *database.Batch, scope *url.URL, query *api.FactomTokenQuery) (api.Record, error) {
	if query.TxID != nil {
		v, err := batch.FactomTransaction([32]byte(query.TxID)).Main().Get()
		if err != nil {
			return nil, errors.UnknownError.WithFormat("load Factom transaction %x: %w", query.TxID, err)
		}
		return &api.FactomTokenRecord{Value: v}, nil
	}

	index := batch.Account(scope).FactomTokens()
	if query.Index != nil {
		return queryFactomToken(batch, scope, index, *query.Index)
	}

	total, err := index.Count()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load the Factom token index of %v: %w", scope, err)
	}
	r := new(api.RecordRange[*api.FactomTokenRecord])
	r.Total = uint64(total)
	allocRange(r, query.Range, zeroBased)
	for i := range r.Records {
		r.Records[i], err = queryFactomToken(batch, scope, index, r.Start+uint64(i))
		if err != nil {
			return nil, err
		}
	}
	return r, nil
}

func queryFactomToken(batch *database.Batch, scope *url.URL, index interface {
	Get(int) ([32]byte, error)
}, i uint64) (*api.FactomTokenRecord, error) {
	h, err := index.Get(int(i))
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load entry %d of the Factom token index of %v: %w", i, scope, err)
	}
	v, err := batch.FactomTransaction(h).Main().Get()
	if err != nil {
		return nil, errors.UnknownError.WithFormat("load Factom transaction %x: %w", h, err)
	}
	return &api.FactomTokenRecord{Account: scope, Index: &i, Value: v}, nil
}
