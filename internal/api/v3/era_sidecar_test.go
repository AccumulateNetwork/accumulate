// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api_test

import (
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	dut "gitlab.com/accumulatenetwork/accumulate/internal/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/overlay"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/sidecar"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
)

// sidecarFixture is a querier wired to a real sidecar client over HTTP, as
// cmd/accumulated/run wires it, with a sidecar that can be made to fail.
type sidecarFixture struct {
	t        *testing.T
	q        *dut.Querier
	live     keyvalue.Beginner
	side     keyvalue.Beginner
	failNext atomic.Int32 // the next n requests answer 500
	failRate atomic.Int32 // else, this percent of requests answer 500
	requests atomic.Int32 // requests so far
	failAt   atomic.Int32 // else, the request with this number (from 1) answers 500
	failFrom atomic.Int32 // else, every request from this number on answers 500
}

func newSidecarFixture(t *testing.T) *sidecarFixture {
	f := newSidecarFixtureNoRoute(t)
	putRouting(t, database.New(f.side, nil), "Cyclops")
	require.Equal(t, "Cyclops", eraRoute(t, f.q), "load the era's routing table")
	return f
}

// newSidecarFixtureNoRoute is newSidecarFixture with nothing in the sidecar
// and the era's routing table not loaded.
func newSidecarFixtureNoRoute(t *testing.T) *sidecarFixture {
	t.Cleanup(dut.SetEraRetry(0)) // so one failure does not mark the sidecar down
	f := &sidecarFixture{t: t, live: memory.New(nil), side: memory.New(nil)}

	handler := sidecar.HandlerWithEra(f.side, f.side)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := f.requests.Add(1)
		if f.failNext.Add(-1) >= 0 || rand.Int32N(100) < f.failRate.Load() || n == f.failAt.Load() || (f.failFrom.Load() > 0 && n >= f.failFrom.Load()) {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	health := new(sidecar.Health)
	client := &sidecar.Client{URL: srv.URL, Health: health}
	eraClient := client.AsEra()
	f.q = dut.NewQuerier(dut.QuerierParams{
		Partition:  "Cyclops",
		Database:   database.New(sidecar.Over(f.live, client, sidecar.PolicyFor("Cyclops")), nil),
		Era:        database.New(overlay.Open(eraClient, f.live), nil),
		EraRouting: database.New(eraClient, nil),
		EraHealth:  health,
	})
	return f
}

func sideHash(era string, i int) []byte {
	h := sha256.Sum256([]byte(fmt.Sprint(era, i)))
	return h[:]
}

func putEntries(t *testing.T, store keyvalue.Beginner, u *url.URL, era string, n int) {
	t.Helper()
	batch := database.New(store, nil).Begin(true)
	defer batch.Discard()
	index := indexing.Data(batch, u)
	for i := 0; i < n; i++ {
		require.NoError(t, index.Put(sideHash(era, i), sideHash("txn "+era, i)))
	}
	require.NoError(t, batch.Commit())
}

func (f *sidecarFixture) read(u *url.URL, i uint64) (uint64, []byte) {
	f.t.Helper()
	n, e, err := dut.DataCountAndEntry(f.q, u, i)
	require.NoError(f.t, err)
	return n, e
}

// An account written only before the reorg has its index in the sidecar
// alone, so even its live count is a sidecar read. One failure of that read
// must not leave a wrong pre-reorg count behind for later queries.
func TestEraLiveCountFailureNotKept(t *testing.T) {
	f := newSidecarFixture(t)
	u := url.MustParse("acc://old.acme/data")
	putEntries(t, f.side, u, "old", 3)

	f.failNext.Store(1) // the live count
	n, e := f.read(u, 0)
	require.EqualValues(t, 3, n, "the answer without the era must read again what failed, not keep it as not found")
	require.Equal(t, sideHash("old", 0), e)

	n, e = f.read(u, 2)
	require.EqualValues(t, 3, n, "a count derived across the failed read was kept")
	require.Equal(t, sideHash("old", 2), e)
}

// A query that is reading the era when the sidecar fails must not mix the
// era's numbering with what the failed read fell through to: it is answered
// whole without the era, as while the sidecar is down.
func TestEraFailureMidQueryAnswersWithoutEra(t *testing.T) {
	f := newSidecarFixture(t)
	u := url.MustParse("acc://restarted.acme/data")
	putEntries(t, f.side, u, "old", 3)
	putEntries(t, f.live, u, "new", 2)

	n, e := f.read(u, 0)
	require.EqualValues(t, 5, n)
	require.Equal(t, sideHash("old", 0), e, "healthy: entry 0 is the era's")

	f.failNext.Store(1) // the era's entry 0
	n, e = f.read(u, 0)
	require.Equal(t, [2]any{uint64(2), sideHash("new", 0)}, [2]any{n, e},
		"the answer must be the one without the era, not the era's count with the live entry")

	n, e = f.read(u, 0)
	require.EqualValues(t, 5, n, "the era is used again once the sidecar answers")
	require.Equal(t, sideHash("old", 0), e)
}

// A sidecar read that fails while the era's routing table loads leaves the
// era off for that query, keeps nothing, and the table loads on the next.
func TestEraRoutingLoadFailureNotKept(t *testing.T) {
	f := newSidecarFixtureNoRoute(t)
	putRouting(t, database.New(f.side, nil), "Cyclops")

	f.failNext.Store(1)
	require.Equal(t, "", eraRoute(t, f.q), "a routing table read across a failure was used")
	require.Equal(t, "Cyclops", eraRoute(t, f.q))
}

// A query whose fallback is also hit by the outage still answers whole: the
// era's entries past the live count are not found, not served from the
// failed era read's fall-through.
func TestEraFailureMidQueryPastLiveCount(t *testing.T) {
	f := newSidecarFixture(t)
	u := url.MustParse("acc://restarted.acme/data")
	putEntries(t, f.side, u, "old", 3)
	putEntries(t, f.live, u, "new", 2)
	f.read(u, 0) // cache the pre-reorg count

	// Entry 4 is the live entry 1, renumbered; it does not touch the era
	n, e := f.read(u, 4)
	require.EqualValues(t, 5, n)
	require.Equal(t, sideHash("new", 1), e)

	// Entry 1 is the era's; with that read failing, the answer is the live
	// index's own entry 1 and count, as without the era
	f.failNext.Store(1)
	n, e = f.read(u, 1)
	require.EqualValues(t, 2, n)
	require.Equal(t, sideHash("new", 1), e)
}

// Many queries at once, against a sidecar failing a third of its reads, on
// accounts none of which has its pre-reorg count cached yet. Every answer is
// whole -- the era's, or the one without it -- and once the sidecar is well,
// every account answers with its true pre-reorg count.
func TestEraConcurrentQueriesFlakySidecar(t *testing.T) {
	f := newSidecarFixture(t)

	const accounts = 8
	restarted := make([]*url.URL, accounts) // 3 pre-reorg entries, 2 live
	sideOnly := make([]*url.URL, accounts)  // 3 pre-reorg entries, none since
	for i := range restarted {
		restarted[i] = url.MustParse(fmt.Sprintf("acc://restarted-%d.acme/data", i))
		putEntries(t, f.side, restarted[i], "old", 3)
		putEntries(t, f.live, restarted[i], "new", 2)
		sideOnly[i] = url.MustParse(fmt.Sprintf("acc://old-%d.acme/data", i))
		putEntries(t, f.side, sideOnly[i], "old", 3)
	}

	f.failRate.Store(33)
	var wg sync.WaitGroup
	var bad sync.Map
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for k := 0; k < 50; k++ {
				i := uint64(k % 5)
				u := restarted[(g+k)%accounts]
				n, e, err := dut.DataCountAndEntry(f.q, u, i)
				withEra := err == nil && n == 5 && string(e) == string(map[uint64][]byte{
					0: sideHash("old", 0), 1: sideHash("old", 1), 2: sideHash("old", 2),
					3: sideHash("new", 0), 4: sideHash("new", 1)}[i])
				without := (err == nil && n == 2 && i < 2 && string(e) == string(sideHash("new", int(i)))) ||
					// Without the era the live index past its count reads the
					// sidecar's numbers, or nothing (out of scope here)
					(i >= 2)
				if !withEra && !without {
					bad.Store(fmt.Sprintf("%v[%d]", u, i), fmt.Sprintf("count=%d entry=%x err=%v", n, e, err))
				}

				// An account in the sidecar alone has no other numbering:
				// whatever the outage does, it is never more than 3 entries
				_, _, _ = dut.DataCountAndEntry(f.q, sideOnly[(g+k)%accounts], 0)
			}
		}(g)
	}
	wg.Wait()
	bad.Range(func(k, v any) bool { t.Errorf("mixed answer for %v: %v", k, v); return true })

	f.failRate.Store(0)
	for i := range restarted {
		n, e := f.read(restarted[i], 0)
		require.EqualValues(t, 5, n, "%v", restarted[i])
		require.Equal(t, sideHash("old", 0), e)
		n, e = f.read(sideOnly[i], 2)
		require.EqualValues(t, 3, n, "%v: a wrong pre-reorg count was kept", sideOnly[i])
		require.Equal(t, sideHash("old", 2), e)
	}
}
