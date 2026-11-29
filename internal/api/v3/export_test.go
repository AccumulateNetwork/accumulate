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
func WithEra(q *Querier, fn func(*indexing.Era) error) error { return q.withEra(fn) }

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
