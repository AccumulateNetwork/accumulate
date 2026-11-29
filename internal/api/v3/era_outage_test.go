// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package api_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	dut "gitlab.com/accumulatenetwork/accumulate/internal/api/v3"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/indexing"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// putRouting writes a routing table whose only route sends everything to
// partition into db, as the era's routing account.
func putRouting(t *testing.T, db *database.Database, partition string) {
	t.Helper()
	table := &protocol.RoutingTable{Routes: []protocol.Route{{Length: 0, Value: 0, Partition: partition}}}
	tb, err := table.MarshalBinary()
	require.NoError(t, err)
	routing := protocol.DnUrl().JoinPath(protocol.Routing)
	require.NoError(t, db.Update(func(batch *database.Batch) error {
		return batch.Account(routing).Main().Put(&protocol.DataAccount{Url: routing, Entry: &protocol.AccumulateDataEntry{Data: [][]byte{tb}}})
	}))
}

// eraRoute calls withEra and returns where the era routes acc://foo.acme, or
// "" if the querier answered without its era.
func eraRoute(t *testing.T, q *dut.Querier) string {
	t.Helper()
	var got string
	err := dut.WithEra(q, func(era *indexing.Era) error {
		if era == nil {
			return nil
		}
		var err error
		got, err = era.Route(url.MustParse("acc://foo.acme"))
		return err
	})
	require.NoError(t, err, "a missing era must not fail the query")
	return got
}

// While the sidecar cannot give the era's routing table, the querier answers
// without the era instead of failing; once the table can be read, it is used.
func TestEraOutageAnswersWithoutEra(t *testing.T) {
	defer dut.SetEraRetry(0)()

	era := database.OpenInMemory(nil)
	q := dut.NewQuerier(dut.QuerierParams{Partition: "Cyclops", Database: database.OpenInMemory(nil), Era: era})

	require.Equal(t, "", eraRoute(t, q), "no routing table: answer without the era")

	putRouting(t, era, "Apollo")
	require.Equal(t, "Apollo", eraRoute(t, q), "the era is used once its routing table is readable")
}

// The era's routing table is read from the sidecar's era alone. When the
// sidecar is down, a read through the era falls through to the live store; it
// must not pick up (and keep) the live routing table as the era's.
func TestEraRoutingIgnoresLiveFallThrough(t *testing.T) {
	defer dut.SetEraRetry(0)()

	sidecarEra := database.OpenInMemory(nil) // the sidecar, down: answers nothing
	throughLive := database.OpenInMemory(nil)
	putRouting(t, throughLive, "Live") // the era as seen through the live store

	q := dut.NewQuerier(dut.QuerierParams{Partition: "Directory", Database: database.OpenInMemory(nil), Era: throughLive, EraRouting: sidecarEra})
	require.Equal(t, "", eraRoute(t, q), "the live routing table was taken as the era's")

	putRouting(t, sidecarEra, "Apollo") // the sidecar is back
	require.Equal(t, "Apollo", eraRoute(t, q))
}

// After a failure the querier waits before trying the sidecar again, so an
// outage does not cost every query a round trip.
func TestEraRetryWaits(t *testing.T) {
	era := database.OpenInMemory(nil)
	q := dut.NewQuerier(dut.QuerierParams{Partition: "Cyclops", Database: database.OpenInMemory(nil), Era: era})

	require.Equal(t, "", eraRoute(t, q))
	putRouting(t, era, "Apollo")
	require.Equal(t, "", eraRoute(t, q), "retried within the wait")
}

// fakeHealth is an [dut.EraHealth] a test controls. If flapping, every call
// to Failures reports a new failure.
type fakeHealth struct {
	down     bool
	flapping bool
	failures uint64
}

func (h *fakeHealth) Failures() uint64 {
	if h.flapping {
		h.failures++
	}
	return h.failures
}

func (h *fakeHealth) Down(time.Duration) bool { return h.down }

// While the sidecar is failing, the querier answers without the era even
// though it loaded the era's routing table before the outage.
func TestEraDownAnswersWithoutEra(t *testing.T) {
	era := database.OpenInMemory(nil)
	putRouting(t, era, "Apollo")
	health := new(fakeHealth)
	q := dut.NewQuerier(dut.QuerierParams{Partition: "Cyclops", Database: database.OpenInMemory(nil), Era: era, EraHealth: health})

	require.Equal(t, "Apollo", eraRoute(t, q))
	health.down = true
	require.Equal(t, "", eraRoute(t, q), "the era was used while the sidecar was down")
	health.down = false
	require.Equal(t, "Apollo", eraRoute(t, q))
}

// A pre-reorg count worked out while a sidecar read failed is not kept: the
// failed read looked like a missing entry, so the count may be wrong.
func TestEraDataViewNotCachedAcrossFailure(t *testing.T) {
	live, eraDB := database.OpenInMemory(nil), database.OpenInMemory(nil)
	u := url.MustParse("acc://foo.acme/data")
	health := &fakeHealth{flapping: true}
	q := dut.NewQuerier(dut.QuerierParams{Partition: "Cyclops", Database: live, Era: eraDB, EraHealth: health})

	lb := live.Begin(false)
	defer lb.Discard()
	eb := eraDB.Begin(false)
	defer eb.Discard()
	era := &indexing.Era{Batch: eb}

	usesEra, cached, err := dut.DataView(q, lb, era, u)
	require.NoError(t, err)
	require.False(t, usesEra, "a view derived across a failed read used the era")
	require.False(t, cached, "a count derived across a failed read was kept")

	health.flapping = false
	usesEra, cached, err = dut.DataView(q, lb, era, u)
	require.NoError(t, err)
	require.True(t, usesEra)
	require.True(t, cached)
}
