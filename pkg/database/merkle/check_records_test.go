// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package merkle

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gitlab.com/accumulatenetwork/accumulate/internal/database/smt/common"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
)

// restoredChain is a chain whose head came from a snapshot, as genesis loads
// every chain: the head, with the entries since its last mark point in
// HashList, no Element records, and the count it was restored at
// (RestoredAt). Then more entries are appended the ordinary way.
func restoredChain(t *testing.T, kv keyvalue.ChangeSet, restored, appended int) (*Chain, *common.RandHash) {
	t.Helper()
	rh := new(common.RandHash)
	head := new(State)
	for i := 0; i < restored; i++ {
		head.AddEntry(rh.NextList())
	}
	m := testChain(keyvalue.RecordStore{Store: kv}, 8, "restored")
	require.NoError(t, m.Head().Put(head))
	require.NoError(t, m.RestoredAt().Put(uint64(restored)))
	for i := 0; i < appended; i++ {
		require.NoError(t, m.AddEntry(rh.NextList(), false))
	}
	require.NoError(t, m.Commit())
	return testChain(keyvalue.RecordStore{Store: kv}, 8, "restored"), rh
}

// TestCheckRecordsPassesAChainRestoredFromASnapshot: the entries a snapshot
// restored have no Element records; they are held in the Tail records the
// first append moved them into, and every one of them reads. Below the count
// the restore recorded, such a chain is whole: a node restarted on it is not
// torn. Before, CheckRecords required an Element record for each of the
// newest entries, and a network restarted in its first blocks found every
// validator's ledger "torn" (element 0 missing).
func TestCheckRecordsPassesAChainRestoredFromASnapshot(t *testing.T) {
	kv := memory.New(nil).Begin(nil, true)
	m, rh := restoredChain(t, kv, 10, 40)
	_, err := m.Element(0).Get()
	require.Error(t, err, "precondition: a restored entry has no Element record")
	h, err := m.Entry(0)
	require.NoError(t, err)
	require.Equal(t, rh.List[0], h, "the restored entry reads")
	require.NoError(t, m.CheckRecords(64), "a chain restored from a snapshot is not torn")
}

// TestCheckRecordsStillNamesAnEntryNotHeld: an entry that neither an Element
// record nor the chain's Tail or mark point records hold is still named.
func TestCheckRecordsStillNamesAnEntryNotHeld(t *testing.T) {
	t.Run("a short tail chunk", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m, _ := restoredChain(t, kv, 10, 5)
		chunk, err := m.Tail(0).Get()
		require.NoError(t, err)
		chunk.Hashes = chunk.Hashes[:3]
		require.NoError(t, m.Tail(0).Put(chunk))
		require.NoError(t, m.Commit())
		err = testChain(keyvalue.RecordStore{Store: kv}, 8, "restored").CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "tail chunk 0 holds 3 hashes")
	})

	t.Run("an entry below a mark point whose state is gone", func(t *testing.T) {
		// Mark power 2: a mark point every 4 entries, so 10 entries leave
		// two closed sets below the open one.
		kv := memory.New(nil).Begin(nil, true)
		var rh common.RandHash
		m := NewChain(nil, keyvalue.RecordStore{Store: kv}, record.NewKey("closed"), 2, ChainTypeUnknown, "chain")
		for i := 0; i < 10; i++ {
			require.NoError(t, m.AddEntry(rh.NextList(), false))
		}
		require.NoError(t, m.Commit())
		require.NoError(t, m.CheckRecords(64), "precondition: the chain is whole")
		require.NoError(t, kv.Delete(m.Element(0).Key()))
		require.NoError(t, kv.Delete(m.States(3).Key()))
		m = NewChain(nil, keyvalue.RecordStore{Store: kv}, record.NewKey("closed"), 2, ChainTypeUnknown, "chain")
		err := m.CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "0 of 10")
	})
}

// TestCheckRecordsNamesAnElementNeverFlushed: a kill that loses the
// write-once records of the newest append -- Element, ElementIndex and
// Intermediate, which BlockchainDB writes to its permanent layer -- while the
// head, the Tail chunk and the mark point reached the store. The entry still
// reads from its Tail chunk or mark point, but its Element record is gone
// (and with it IndexOf), so the store is torn (executor.md, "Sync": "an
// element never flushed"; run 20261002T145702Z lost anchors.MainChain
// Element 3937).
func TestCheckRecordsNamesAnElementNeverFlushed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		power int64
		n     int
	}{
		{"open set, in a tail chunk", 8, 40},
		{"closed set, in its mark point", 2, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := memory.New(nil).Begin(nil, true)
			var rh common.RandHash
			key := record.NewKey("torn", tc.name)
			for i := 0; i < tc.n; i++ {
				m := NewChain(nil, keyvalue.RecordStore{Store: kv}, key, tc.power, ChainTypeUnknown, "chain")
				require.NoError(t, m.AddEntry(rh.NextList(), false))
				require.NoError(t, m.Commit())
			}
			m := NewChain(nil, keyvalue.RecordStore{Store: kv}, key, tc.power, ChainTypeUnknown, "chain")
			require.NoError(t, m.CheckRecords(64), "precondition: whole")
			loseNewestAppend(t, kv, m, rh.List, tc.n)
			m = NewChain(nil, keyvalue.RecordStore{Store: kv}, key, tc.power, ChainTypeUnknown, "chain")
			_, err := m.IndexOf(rh.List[tc.n-1])
			require.Error(t, err, "precondition: the element index of the newest entry is gone")
			require.Error(t, m.CheckRecords(64), "a store whose newest element was never flushed passes as whole")
		})
	}
}

// loseNewestAppend deletes the write-once records of entry n-1.
func loseNewestAppend(t *testing.T, kv keyvalue.ChangeSet, m *Chain, hashes [][]byte, n int) {
	t.Helper()
	last := uint64(n - 1)
	require.NoError(t, kv.Delete(m.Element(last).Key()))
	require.NoError(t, kv.Delete(m.ElementIndex(hashes[last]).Key()))
	for h := uint64(1); h < 10; h++ {
		_ = kv.Delete(m.Intermediate(last, h).Key())
	}
}

// TestCheckRecordsAtTheEdgesOfARestoredPrefix: a chain restored from a
// snapshot and never appended to since passes, its open set in the head or
// standing at a mark point; a restored chain whose one append since lost its
// Element record is torn, whether or not the append closed a mark set; an
// Element missing at or above the restored count is torn.
func TestCheckRecordsAtTheEdgesOfARestoredPrefix(t *testing.T) {
	// restore writes what a snapshot restore writes: the head, carrying the
	// open set, and the mark point of each closed set (snapshot
	// Chain.RestoreHead and RestoreMarkPointRange).
	restore := func(t *testing.T, kv keyvalue.ChangeSet, power int64, n int) (*Chain, *common.RandHash) {
		t.Helper()
		rh := new(common.RandHash)
		freq := 1 << power
		m := testChain(keyvalue.RecordStore{Store: kv}, power, "edge")
		head := new(State)
		for i := 0; i < n; i++ {
			head.AddEntry(rh.NextList())
			if (i+1)%freq == 0 {
				mark := head.Copy()
				mark.HashList = rh.List[i+1-freq : i+1]
				require.NoError(t, m.States(uint64(i)).Put(mark))
				head.HashList = nil
			}
		}
		require.NoError(t, m.Head().Put(head))
		require.NoError(t, m.RestoredAt().Put(uint64(n)))
		require.NoError(t, m.Commit())
		return testChain(keyvalue.RecordStore{Store: kv}, power, "edge"), rh
	}

	t.Run("restored, never appended", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m, _ := restore(t, kv, 8, 10)
		require.NoError(t, m.CheckRecords(64))
	})

	t.Run("restored at a mark point, never appended", func(t *testing.T) {
		// A snapshot head at a mark point carries no open set; its mark
		// point state holds the set (RestoreMarkPointRange).
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		st := new(State)
		for i := 0; i < 4; i++ {
			st.AddEntry(rh.NextList())
		}
		m := testChain(keyvalue.RecordStore{Store: kv}, 2, "edge")
		require.NoError(t, m.States(3).Put(st))
		head := st.Copy()
		head.HashList = nil
		require.NoError(t, m.Head().Put(head))
		require.NoError(t, m.RestoredAt().Put(4))
		require.NoError(t, m.Commit())
		m = testChain(keyvalue.RecordStore{Store: kv}, 2, "edge")
		require.NoError(t, m.CheckRecords(64))
	})

	t.Run("restored, one append whose element was lost", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m, rh := restore(t, kv, 8, 10)
		require.NoError(t, m.AddEntry(rh.NextList(), false))
		require.NoError(t, m.Commit())
		m = testChain(keyvalue.RecordStore{Store: kv}, 8, "edge")
		require.NoError(t, m.CheckRecords(64), "precondition: whole")
		loseNewestAppend(t, kv, m, rh.List, 11)
		m = testChain(keyvalue.RecordStore{Store: kv}, 8, "edge")
		err := m.CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "element 10 of 11 is missing")
	})

	t.Run("restored, one append that closed a mark set and lost its element", func(t *testing.T) {
		// Mark power 2: restored at 11, the append is entry 11 and closes
		// the set at 12. No Element record is in the window; the restored
		// count, 11, is what says entry 11 was appended.
		kv := memory.New(nil).Begin(nil, true)
		m, rh := restore(t, kv, 2, 11)
		require.NoError(t, m.AddEntry(rh.NextList(), false))
		require.NoError(t, m.Commit())
		m = testChain(keyvalue.RecordStore{Store: kv}, 2, "edge")
		require.NoError(t, m.CheckRecords(64), "precondition: whole")
		loseNewestAppend(t, kv, m, rh.List, 12)
		m = testChain(keyvalue.RecordStore{Store: kv}, 2, "edge")
		err := m.CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "element 11 of 12 is missing")
	})

	t.Run("a restored entry no record holds", func(t *testing.T) {
		// Below the restored count an entry need not have its Element
		// record, but it must read: here the mark point that holds the
		// first closed set is gone.
		kv := memory.New(nil).Begin(nil, true)
		m, _ := restore(t, kv, 2, 10)
		require.NoError(t, m.CheckRecords(64), "precondition: whole")
		require.NoError(t, kv.Delete(m.States(3).Key()))
		m = testChain(keyvalue.RecordStore{Store: kv}, 2, "edge")
		err := m.CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "restored entry 0 of 10 is not held")
	})

	t.Run("an element missing after one that is present", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m, rh := restore(t, kv, 8, 10)
		for i := 0; i < 5; i++ {
			require.NoError(t, m.AddEntry(rh.NextList(), false))
		}
		require.NoError(t, m.Commit())
		require.NoError(t, kv.Delete(m.Element(12).Key()))
		m = testChain(keyvalue.RecordStore{Store: kv}, 8, "edge")
		err := m.CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "element 12 of 15 is missing")
	})
}

// TestCheckRecordsNamesTearsTheHeadAdvancedPast: one commit's records written
// in map order, some of each layer lost, the head advanced. Every case is an
// appended entry that lost its Element (and ElementIndex), and each is torn:
// on a chain grown from its first entry the rule is #4507's, and on a
// restored chain every entry at or above the restored count is checked as
// on a grown one.
func TestCheckRecordsNamesTearsTheHeadAdvancedPast(t *testing.T) {
	chain := func(kv keyvalue.ChangeSet, power int64) *Chain {
		return NewChain(nil, keyvalue.RecordStore{Store: kv}, record.NewKey("advanced"), power, ChainTypeUnknown, "chain")
	}
	appendN := func(t *testing.T, kv keyvalue.ChangeSet, power int64, rh *common.RandHash, n int) {
		t.Helper()
		m := chain(kv, power)
		for i := 0; i < n; i++ {
			require.NoError(t, m.AddEntry(rh.NextList(), false))
		}
		require.NoError(t, m.Commit())
	}
	losePerm := func(t *testing.T, kv keyvalue.ChangeSet, power int64, rh *common.RandHash, from, to int) {
		t.Helper()
		m := chain(kv, power)
		for i := from; i < to; i++ {
			require.NoError(t, kv.Delete(m.Element(uint64(i)).Key()))
			require.NoError(t, kv.Delete(m.ElementIndex(rh.List[i]).Key()))
			for h := uint64(1); h < 12; h++ {
				_ = kv.Delete(m.Intermediate(uint64(i), h).Key())
			}
		}
	}
	saveTail := func(t *testing.T, kv keyvalue.ChangeSet, power int64) map[uint64]*TailChunk {
		t.Helper()
		m := chain(kv, power)
		out := map[uint64]*TailChunk{}
		for k := uint64(0); k < 64; k++ {
			c, err := m.Tail(k).Get()
			require.NoError(t, err)
			cp := *c
			cp.Hashes = append([][]byte(nil), c.Hashes...)
			out[k] = &cp
		}
		return out
	}
	revertTail := func(t *testing.T, kv keyvalue.ChangeSet, power int64, saved map[uint64]*TailChunk) {
		t.Helper()
		m := chain(kv, power)
		for k, c := range saved {
			if c.Index == 0 && len(c.Hashes) == 0 {
				_ = kv.Delete(m.Tail(k).Key())
				continue
			}
			require.NoError(t, m.Tail(k).Put(c))
		}
		require.NoError(t, m.Commit())
	}

	t.Run("grown chain, one commit of 100 appends, the oldest 10 in the window lost", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		appendN(t, kv, 8, rh, 10)
		appendN(t, kv, 8, rh, 100)
		require.NoError(t, chain(kv, 8).CheckRecords(64), "precondition: whole")
		losePerm(t, kv, 8, rh, 46, 56) // the window is [46, 110)
		_, err := chain(kv, 8).IndexOf(rh.List[50])
		require.Error(t, err, "precondition: entry 50 lost its element index")
		require.Error(t, chain(kv, 8).CheckRecords(64))
	})

	t.Run("grown chain, a commit ending on a mark point, its write-once records and Tail write lost", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		appendN(t, kv, 8, rh, 156)
		before := saveTail(t, kv, 8)
		appendN(t, kv, 8, rh, 100) // count 256: a mark point
		require.NoError(t, chain(kv, 8).CheckRecords(64), "precondition: whole")
		losePerm(t, kv, 8, rh, 156, 256)
		revertTail(t, kv, 8, before)
		require.Error(t, chain(kv, 8).CheckRecords(64))
	})

	t.Run("restored at 10, the first commit closes a mark set, its write-once records and Tail lost", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		m := chain(kv, 2)
		head := new(State)
		for i := 0; i < 10; i++ {
			head.AddEntry(rh.NextList())
			if (i+1)%4 == 0 {
				mark := head.Copy()
				mark.HashList = rh.List[i+1-4 : i+1]
				require.NoError(t, m.States(uint64(i)).Put(mark))
				head.HashList = nil
			}
		}
		require.NoError(t, m.Head().Put(head))
		require.NoError(t, m.RestoredAt().Put(10))
		require.NoError(t, m.Commit())
		before := saveTail(t, kv, 2)
		appendN(t, kv, 2, rh, 2) // entries 10, 11: count 12, a mark point
		require.NoError(t, chain(kv, 2).CheckRecords(64), "precondition: whole")
		losePerm(t, kv, 2, rh, 10, 12)
		revertTail(t, kv, 2, before)
		hd, err := chain(kv, 2).Head().Get()
		require.NoError(t, err)
		require.Equal(t, int64(12), hd.Count, "precondition: the head advanced")
		err = chain(kv, 2).CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "element 10 of 12 is missing")
	})
}

// TestCheckRecordsWithoutARestoredCountIsTheEarlierRule: a chain with no
// RestoredAt record -- grown from its first entry, or restored before the
// record existed -- is checked exactly as #4507 checked it: a restored
// layout without the record is reported, element 0 missing.
func TestCheckRecordsWithoutARestoredCountIsTheEarlierRule(t *testing.T) {
	kv := memory.New(nil).Begin(nil, true)
	m, _ := restoredChain(t, kv, 10, 40)
	require.NoError(t, m.CheckRecords(64), "precondition: whole with the record")
	require.NoError(t, kv.Delete(m.RestoredAt().Key()))
	m = testChain(keyvalue.RecordStore{Store: kv}, 8, "restored")
	err := m.CheckRecords(64)
	require.Error(t, err)
	require.Contains(t, err.Error(), "element 0 of 50 is missing")
}

// TestCheckRecordsNamesARestoredCountAboveTheHead: a RestoredAt above the
// head (kept from an earlier restore, or written while the head was not)
// would exempt entries appended since, so a lost Element among them would
// pass. Such a record is reported.
func TestCheckRecordsNamesARestoredCountAboveTheHead(t *testing.T) {
	t.Run("an appended entry lost its records", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		m := testChain(keyvalue.RecordStore{Store: kv}, 8, "stale")
		require.NoError(t, m.RestoredAt().Put(50)) // stale: no head at 50
		require.NoError(t, m.Commit())
		for i := 0; i < 4; i++ {
			m := testChain(keyvalue.RecordStore{Store: kv}, 8, "stale")
			for j := 0; j < 5; j++ {
				require.NoError(t, m.AddEntry(rh.NextList(), false))
			}
			require.NoError(t, m.Commit())
		}
		m = testChain(keyvalue.RecordStore{Store: kv}, 8, "stale")
		loseNewestAppend(t, kv, m, rh.List, 20)
		_, err := m.Element(19).Get()
		require.Error(t, err, "precondition: entry 19 lost its Element record")
		err = testChain(keyvalue.RecordStore{Store: kv}, 8, "stale").CheckRecords(64)
		require.Error(t, err, "a record above the head exempted an appended entry")
	})

	t.Run("one above the head, every record present", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m, _ := restoredChain(t, kv, 10, 0)
		require.NoError(t, m.CheckRecords(64), "precondition: restored at the head is whole")
		require.NoError(t, m.RestoredAt().Put(11))
		require.NoError(t, m.Commit())
		err := testChain(keyvalue.RecordStore{Store: kv}, 8, "restored").CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "restored at 11, above the head at 10")
	})

	t.Run("an empty chain holding a stale record", func(t *testing.T) {
		// A kill between the data and the record commits of a second
		// restore that left the chain empty
		kv := memory.New(nil).Begin(nil, true)
		m := testChain(keyvalue.RecordStore{Store: kv}, 8, "empty")
		require.NoError(t, m.RestoredAt().Put(7))
		require.NoError(t, m.Commit())
		err := testChain(keyvalue.RecordStore{Store: kv}, 8, "empty").CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "restored at 7, above the head at 0")
	})

	t.Run("an empty chain with a cleared record", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m := testChain(keyvalue.RecordStore{Store: kv}, 8, "cleared")
		require.NoError(t, m.RestoredAt().Put(0))
		require.NoError(t, m.Commit())
		require.NoError(t, testChain(keyvalue.RecordStore{Store: kv}, 8, "cleared").CheckRecords(64))
	})
}

// TestCheckRecordsNamesAnElementNotIndexed: an appended entry whose Element
// record is present and whose ElementIndex record is not is torn, since
// IndexOf answers "no" for it. A chain that repeats a hash
// indexes only its later position, and is whole.
func TestCheckRecordsNamesAnElementNotIndexed(t *testing.T) {
	t.Run("grown chain", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		m := testChain(keyvalue.RecordStore{Store: kv}, 8, "grown")
		for i := 0; i < 20; i++ {
			require.NoError(t, m.AddEntry(rh.NextList(), false))
		}
		require.NoError(t, m.Commit())
		require.NoError(t, m.CheckRecords(64), "precondition: whole")
		require.NoError(t, kv.Delete(m.ElementIndex(rh.List[19]).Key()))
		err := testChain(keyvalue.RecordStore{Store: kv}, 8, "grown").CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "element 19 of 20 is not indexed")
	})

	t.Run("restored chain, an append since", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		m, rh := restoredChain(t, kv, 10, 5)
		require.NoError(t, m.CheckRecords(64), "precondition: whole")
		require.NoError(t, kv.Delete(m.ElementIndex(rh.List[12]).Key()))
		err := testChain(keyvalue.RecordStore{Store: kv}, 8, "restored").CheckRecords(64)
		require.Error(t, err)
		require.Contains(t, err.Error(), "element 12 of 15 is not indexed")
	})

	t.Run("a repeated hash is whole", func(t *testing.T) {
		kv := memory.New(nil).Begin(nil, true)
		rh := new(common.RandHash)
		m := testChain(keyvalue.RecordStore{Store: kv}, 8, "repeats")
		for i := 0; i < 10; i++ {
			require.NoError(t, m.AddEntry(rh.NextList(), false))
		}
		require.NoError(t, m.AddEntry(rh.List[3], false))
		require.NoError(t, m.Commit())
		at, err := m.IndexOf(rh.List[3])
		require.NoError(t, err)
		require.Equal(t, int64(10), at, "precondition: the index names the later position")
		require.NoError(t, testChain(keyvalue.RecordStore{Store: kv}, 8, "repeats").CheckRecords(64))
	})
}
