// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api

import (
	"time"

	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// SetFaucetClock replaces the faucet's clock, in milliseconds, for tests.
func SetFaucetClock(f *Faucet, now func() uint64) { f.now = now }

// WithEra calls the querier's withEra, for tests.
func WithEra(q *Querier, fn func(*indexing.Era) error) error {
	return q.withEra(nil, func(_ *database.Batch, era *indexing.Era) error { return fn(era) })
}

// SetEraRetry replaces how long a querier waits to retry its era, for tests.
func SetEraRetry(d time.Duration) (restore func()) {
	old := eraRetry
	eraRetry = d
	return func() { eraRetry = old }
}

// DataView calls the querier's dataView and reports whether the view uses the
// era and whether its pre-reorg count is now cached, for tests.
func DataView(q *Querier, batch *database.Batch, era *indexing.Era, u *url.URL) (usesEra, cached bool, err error) {
	v, err := q.dataView(batch, era, u)
	if err != nil {
		return false, false, err
	}
	_, cached = q.dataViews.Load(u.String())
	return v.era != nil, cached, nil
}

// DataCountAndEntry reads, in one query as the querier answers one, the
// account's data count and its entry i.
func DataCountAndEntry(q *Querier, u *url.URL, i uint64) (count uint64, entry []byte, err error) {
	err = q.db.View(func(batch *database.Batch) error {
		_, err := withDataView(q, batch, u, func(_ *database.Batch, dv *dataView) (struct{}, error) {
			var err error
			count, err = dv.Count()
			if err != nil {
				return struct{}{}, err
			}
			entry, err = dv.Entry(i)
			return struct{}{}, err
		})
		return err
	})
	return count, entry, err
}
