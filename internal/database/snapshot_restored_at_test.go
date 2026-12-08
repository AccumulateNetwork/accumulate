// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/exp/ioutil"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// TestARestoredChainRecordsTheCountItWasRestoredAt: a snapshot restore
// writes, for each chain, the count its head had (RestoredAt), and the chain
// is whole by CheckRecords. The record is local: a snapshot collected from
// the restored store does not carry it, the collected snapshot is the same
// bytes as the one restored, and the BPT root does not depend on it.
func TestARestoredChainRecordsTheCountItWasRestoredAt(t *testing.T) {
	pool := protocol.PartitionUrl("BVN0").JoinPath(protocol.AnchorPool)

	db := database.OpenInMemory(nil)
	batch := db.Begin(true)
	defer batch.Discard()
	require.NoError(t, batch.Account(pool).Main().Put(&protocol.AnchorLedger{Url: pool}))
	chain, err := batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
	require.NoError(t, err)
	for i := 0; i < 7; i++ {
		r := sha256.Sum256([]byte(fmt.Sprintf("root %d", i)))
		require.NoError(t, chain.AddEntry(r[:], false))
	}
	require.NoError(t, batch.UpdateBPT())
	require.NoError(t, batch.Commit())
	_, err = db.Begin(false).Account(pool).AnchorChain(protocol.Directory).Root().Inner().RestoredAt().Get()
	require.Error(t, err, "precondition: a chain grown from its first entry has no restored count")

	first := new(ioutil.Buffer)
	_, err = db.Collect(first, nil, nil)
	require.NoError(t, err)

	restored := database.OpenInMemory(nil)
	require.NoError(t, database.Restore(restored, ioutil.NewBuffer(first.Bytes()), nil))
	view := restored.Begin(false)
	defer view.Discard()
	inner := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	at, err := inner.RestoredAt().Get()
	require.NoError(t, err, "the restore wrote no restored count")
	require.Equal(t, uint64(7), at)
	require.NoError(t, inner.CheckRecords(64), "a chain a snapshot restored is torn")

	// Not in a snapshot: collected again, the bytes are the same.
	second := new(ioutil.Buffer)
	_, err = restored.Collect(second, nil, nil)
	require.NoError(t, err)
	require.True(t, bytes.Equal(first.Bytes(), second.Bytes()), "the restored count entered the snapshot")

	// Not in the BPT: the root is the same with the record removed.
	root, err := view.GetBptRootHash()
	require.NoError(t, err)
	edit := restored.Begin(true)
	defer edit.Discard()
	require.NoError(t, edit.Account(pool).AnchorChain(protocol.Directory).Root().Inner().RestoredAt().Put(0))
	require.NoError(t, edit.UpdateBPT())
	after, err := edit.GetBptRootHash()
	require.NoError(t, err)
	require.Equal(t, root, after, "the BPT root depends on the restored count")
}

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

// TestTheRestoredCountIsTheRestoresLastCommit: RestoredAt is written in a
// commit after every other commit of the restore, so that a record means the
// restore completed. Killed before that last commit, the
// store holds the rebuilt hash index and no record, and the chain is checked
// strictly.
func TestTheRestoredCountIsTheRestoresLastCommit(t *testing.T) {
	pool := protocol.PartitionUrl("BVN0").JoinPath(protocol.AnchorPool)
	db := database.OpenInMemory(nil)
	batch := db.Begin(true)
	defer batch.Discard()
	require.NoError(t, batch.Account(pool).Main().Put(&protocol.AnchorLedger{Url: pool}))
	chain, err := batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
	require.NoError(t, err)
	var roots [][]byte
	for i := 0; i < 7; i++ {
		r := sha256.Sum256([]byte(fmt.Sprintf("root %d", i)))
		roots = append(roots, r[:])
		require.NoError(t, chain.AddEntry(r[:], false))
	}
	require.NoError(t, batch.UpdateBPT())
	require.NoError(t, batch.Commit())
	snap := new(ioutil.Buffer)
	_, err = db.Collect(snap, nil, nil)
	require.NoError(t, err)

	whole := &commitCounter{Beginner: memory.New(nil)}
	require.NoError(t, database.Restore(database.New(whole, nil), ioutil.NewBuffer(snap.Bytes()), nil))
	require.Greater(t, whole.commits, 1, "the restored count has no commit of its own")

	cut := &commitCounter{Beginner: memory.New(nil), failAt: whole.commits}
	cdb := database.New(cut, nil)
	require.Error(t, database.Restore(cdb, ioutil.NewBuffer(snap.Bytes()), nil))
	view := cdb.Begin(false)
	defer view.Discard()
	inner := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	_, err = inner.RestoredAt().Get()
	require.Error(t, err, "the restored count landed before the restore's last commit")
	at, err := inner.IndexOf(roots[3])
	require.NoError(t, err, "the hash index is not in the commits before the last")
	require.Equal(t, int64(3), at)
	require.Error(t, inner.CheckRecords(64), "a restored chain with no record is not checked strictly")
}

// TestARestoreOverARestoredStoreClearsTheEarlierCounts: the store holds a
// chain an earlier restore left at 7 entries with RestoredAt 7, and a second
// restore of 7 other entries is killed after its head and Tail records commit
// but before the hash index is rebuilt. The earlier record must not survive
// to equal the new head and exempt entries whose index is of the old ones:
// the restore clears it before it writes anything, and the chain is checked
// strictly.
func TestARestoreOverARestoredStoreClearsTheEarlierCounts(t *testing.T) {
	pool := protocol.PartitionUrl("BVN0").JoinPath(protocol.AnchorPool)
	snapOf := func(prefix string) ([]byte, [][]byte) {
		db := database.OpenInMemory(nil)
		batch := db.Begin(true)
		defer batch.Discard()
		require.NoError(t, batch.Account(pool).Main().Put(&protocol.AnchorLedger{Url: pool}))
		chain, err := batch.Account(pool).AnchorChain(protocol.Directory).Root().Get()
		require.NoError(t, err)
		var roots [][]byte
		for i := 0; i < 7; i++ {
			r := sha256.Sum256([]byte(fmt.Sprintf("%s %d", prefix, i)))
			roots = append(roots, r[:])
			require.NoError(t, chain.AddEntry(r[:], false))
		}
		require.NoError(t, batch.UpdateBPT())
		require.NoError(t, batch.Commit())
		buf := new(ioutil.Buffer)
		_, err = db.Collect(buf, nil, nil)
		require.NoError(t, err)
		return buf.Bytes(), roots
	}
	first, _ := snapOf("root")
	second, roots := snapOf("other")
	opts := func() *database.RestoreOptions { return &database.RestoreOptions{BatchRecordLimit: 1} }

	// The commits of the second restore over a store the first restored
	whole := &commitCounter{Beginner: memory.New(nil)}
	wdb := database.New(whole, nil)
	require.NoError(t, database.Restore(wdb, ioutil.NewBuffer(first), opts()))
	before := whole.commits
	require.NoError(t, database.Restore(wdb, ioutil.NewBuffer(second), opts()))
	n := whole.commits - before

	// Killed just before the commit that rebuilds the hash index, the
	// second restore's last commit but the record commit
	cut := &commitCounter{Beginner: memory.New(nil)}
	cdb := database.New(cut, nil)
	require.NoError(t, database.Restore(cdb, ioutil.NewBuffer(first), opts()))
	cut.failAt = cut.commits + n - 1
	require.Error(t, database.Restore(cdb, ioutil.NewBuffer(second), opts()))

	view := cdb.Begin(false)
	defer view.Discard()
	inner := view.Account(pool).AnchorChain(protocol.Directory).Root().Inner()
	head, err := inner.Head().Get()
	require.NoError(t, err)
	require.Equal(t, int64(7), head.Count)
	h, err := inner.Entry(3)
	require.NoError(t, err)
	require.Equal(t, roots[3], h, "precondition: the replacement entries committed")
	_, err = inner.IndexOf(roots[3])
	require.Error(t, err, "precondition: the replacement hash index committed")
	require.Error(t, inner.CheckRecords(64), "an earlier restore's count exempted a chain whose hash index is of the old entries")
}
