// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package snapshot_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/snapshot"
	ioutil2 "gitlab.com/accumulatenetwork/accumulate/internal/util/io"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// commitCounter is a key-value store whose writable change sets count their
// commits, and whose commit number failAt (from 1) fails without writing: a
// kill just before that commit lands.
type commitCounter struct {
	keyvalue.Beginner
	commits int
	failAt  int
}

type countedChangeSet struct {
	keyvalue.ChangeSet
	c *commitCounter
}

func (c *commitCounter) Begin(prefix *record.Key, writable bool) keyvalue.ChangeSet {
	cs := c.Beginner.Begin(prefix, writable)
	if !writable {
		return cs
	}
	return &countedChangeSet{cs, c}
}

func (s *countedChangeSet) Commit() error {
	s.c.commits++
	if s.c.commits == s.c.failAt {
		s.ChangeSet.Discard()
		return errors.New("killed before this commit")
	}
	return s.ChangeSet.Commit()
}

// TestTheVisitorRecordsTheRestoredCountAfterTheIndex: the snapshot visitor
// restores a system anchor chain with one complete mark set and a short open
// set in several commits: the head and mark points, then the hash index. A
// RestoredAt record means the chain's restore completed, so at no kill between
// those commits may the store hold the head and a record that CheckRecords
// accepts while an entry has no ElementIndex record.
func TestTheVisitorRecordsTheRestoredCountAfterTheIndex(t *testing.T) {
	pool := protocol.PartitionUrl("BVN0").JoinPath(protocol.AnchorPool)
	db := database.OpenInMemory(nil)
	batch := db.Begin(true)
	defer batch.Discard()
	require.NoError(t, batch.Account(pool).Main().Put(&protocol.AnchorLedger{Url: pool}))
	chain, err := batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
	require.NoError(t, err)
	var roots [][]byte
	for i := 0; i < 256+5; i++ {
		r := sha256.Sum256([]byte(fmt.Sprintf("root %d", i)))
		roots = append(roots, r[:])
		require.NoError(t, chain.AddEntry(r[:], false))
	}
	require.NoError(t, batch.UpdateBPT())
	require.NoError(t, batch.Commit())

	buf := new(ioutil2.Buffer)
	w, err := snapshot.Create(buf, new(snapshot.Header))
	require.NoError(t, err)
	batch = db.Begin(true)
	defer batch.Discard()
	require.NoError(t, w.CollectAccounts(batch, snapshot.CollectOptions{}))
	batch.Discard()
	snap := buf.Bytes()

	whole := &commitCounter{Beginner: memory.New(nil)}
	wdb := database.New(whole, nil)
	require.NoError(t, snapshot.Restore(wdb, ioutil2.NewBuffer(snap), nil))
	view := wdb.Begin(false)
	inner := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	at, err := inner.RestoredAt().Get()
	require.NoError(t, err, "the visitor wrote no restored count")
	require.Equal(t, uint64(len(roots)), at)
	require.NoError(t, inner.CheckRecords(64), "a chain the visitor restored is torn")
	view.Discard()

	var headWithoutIndex bool
	for k := 1; k <= whole.commits; k++ {
		cut := &commitCounter{Beginner: memory.New(nil), failAt: k}
		cdb := database.New(cut, nil)
		require.Error(t, snapshot.Restore(cdb, ioutil2.NewBuffer(snap), nil), "killed at commit %d", k)

		view := cdb.Begin(false)
		inner := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
		head, err := inner.Head().Get()
		require.NoError(t, err)
		if head.Count == 0 {
			view.Discard()
			continue
		}
		var unindexed int
		for _, r := range roots {
			if _, err := inner.IndexOf(r); err != nil {
				unindexed++
			}
		}
		if unindexed > 0 {
			headWithoutIndex = true
			require.Error(t, inner.CheckRecords(64), "killed at commit %d: the head committed with %d entries unindexed, and the restored count exempted them", k, unindexed)
		}
		view.Discard()
	}
	require.True(t, headWithoutIndex, "precondition: no kill left the head committed without the hash index")
}
