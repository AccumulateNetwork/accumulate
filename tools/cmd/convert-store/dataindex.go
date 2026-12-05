// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"fmt"
	"log/slog"

	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// A data account's data index (Account.Data: its entry hashes in order, and
// each entry hash's transaction) is an index, and a snapshot carries no
// indexes: restore rebuilds the chain indexes but not this one, so a
// converted store answered "no data entries" for every data account. It
// cannot be rebuilt from the main chain either: on mainnet some data
// accounts' indexes hold entries their main chains do not (bvn-*/votes), and
// a lite data account's index holds only what was written after genesis. So
// it is copied from the source, entry by entry.
//
// The entries genesis imported into a lite data account (the Factom entries)
// were never indexed. With --factom their transactions are held, and the
// index is given them first, in chain order, ahead of the copied entries:
// entry i of the index is then the account's i-th data entry. Neither part
// changes an account's hash: the index is not part of it.

// DataIndexResult reports the data indexes written.
type DataIndexResult struct {
	Accounts       int   // accounts whose index was written
	Copied         int64 // entries copied from the source
	Imports        int64 // genesis imports indexed
	ImportAccounts int
	Unindexed      int64 // genesis imports not indexed: not held, or with no entry hash in their status
	Shifted        []string
}

func (r *DataIndexResult) String() string {
	s := fmt.Sprintf("  data index: %d accounts, %d entries copied from the source, %d genesis imports indexed in %d lite data accounts, %d not (not held, or no entry hash)\n",
		r.Accounts, r.Copied, r.Imports, r.ImportAccounts, r.Unindexed)
	for _, u := range r.Shifted {
		s += fmt.Sprintf("    %s: its copied entries follow its imports\n", u)
	}
	return s
}

// dataIndexBatch is how many index entries are written per commit.
const dataIndexBatch = 50_000

// WriteDataIndexes copies every account's data index from src to dst, the
// converted store, and when imports is set indexes each lite data account's
// genesis imports ahead of it.
func WriteDataIndexes(src, dst *database.Database, partition *url.URL, imports bool) (*DataIndexResult, error) {
	var genesis [32]byte
	var urls []*url.URL
	b := dst.Begin(false)
	g, err := b.Account(partition.JoinPath(protocol.Ledger)).MainChain().Entry(0)
	if err != nil {
		b.Discard()
		return nil, fmt.Errorf("genesis entry: %w", err)
	}
	genesis = [32]byte(g)
	it := b.IterateAccounts()
	for it.Next() {
		urls = append(urls, it.Value().Url())
	}
	b.Discard()
	if it.Err() != nil {
		return nil, it.Err()
	}

	r := new(DataIndexResult)
	for i, u := range urls {
		if i%10_000 == 0 {
			slog.Info("Writing data indexes", "accounts", i, "of", len(urls), "imports", r.Imports, "copied", r.Copied)
		}
		if err := writeDataIndex(src, dst, u, genesis, imports, r); err != nil {
			return r, fmt.Errorf("data index of %v: %w", u, err)
		}
	}
	return r, nil
}

func writeDataIndex(src, dst *database.Database, u *url.URL, genesis [32]byte, imports bool, r *DataIndexResult) error {
	// The source's index
	sb := src.Begin(false)
	defer sb.Discard()
	sd := sb.Account(u).Data()
	n, err := sd.Entry().Count()
	if err != nil {
		return err
	}

	// The imports: entry hash and transaction of each, in chain order
	type pair struct{ entry, txn [32]byte }
	var imp []pair
	if imports {
		b := dst.Begin(false)
		a := b.Account(u)
		k, err := database.GenesisImports(a, genesis)
		if err != nil {
			b.Discard()
			return err
		}
		c := a.MainChain()
		for j := int64(0); j < k; j++ {
			if j%dataIndexBatch == dataIndexBatch-1 {
				// A batch caches what it reads
				b.Discard()
				b = dst.Begin(false)
				c = b.Account(u).MainChain()
			}
			e, err := c.Entry(j)
			if err != nil {
				b.Discard()
				return fmt.Errorf("main chain entry %d: %w", j, err)
			}
			h := [32]byte(e)
			st, err := b.Transaction2(h).Status().Get()
			if err != nil {
				b.Discard()
				return fmt.Errorf("status of %x: %w", h, err)
			}
			res, ok := st.Result.(*protocol.WriteDataResult)
			if !ok || st.Code != errors.Delivered {
				r.Unindexed++
				continue
			}
			imp = append(imp, pair{res.EntryHash, h})
		}
		b.Discard()
	}
	if n == 0 && len(imp) == 0 {
		return nil
	}

	// The index must be empty: it is written whole, here
	b := dst.Begin(true)
	defer func() { b.Discard() }()
	if m, err := b.Account(u).Data().Entry().Count(); err != nil {
		return err
	} else if m != 0 {
		return fmt.Errorf("the converted store already holds a data index of %d entries", m)
	}

	var pending int
	put := func(entry, txn [32]byte) error {
		d := b.Account(u).Data()
		if err := d.Entry().Put(entry); err != nil {
			return err
		}
		if err := d.Transaction(entry).Put(txn); err != nil {
			return err
		}
		pending++
		if pending < dataIndexBatch {
			return nil
		}
		pending = 0
		if err := b.Commit(); err != nil {
			return err
		}
		b = dst.Begin(true)
		return nil
	}
	for _, p := range imp {
		if err := put(p.entry, p.txn); err != nil {
			return err
		}
	}
	for i := 0; i < n; i++ {
		e, err := sd.Entry().Get(i)
		if err != nil {
			return fmt.Errorf("source index entry %d: %w", i, err)
		}
		t, err := sd.Transaction(e).Get()
		if err != nil {
			return fmt.Errorf("source index transaction of %x: %w", e, err)
		}
		if err := put(e, t); err != nil {
			return err
		}
	}
	if err := b.Commit(); err != nil {
		return err
	}

	// Read it back: the copied entries, after the imports, as the source holds them
	cb := dst.Begin(false)
	defer cb.Discard()
	cd := cb.Account(u).Data()
	m, err := cd.Entry().Count()
	if err != nil {
		return err
	}
	if m != len(imp)+n {
		return fmt.Errorf("wrote %d entries, read back %d", len(imp)+n, m)
	}
	for i := 0; i < n; i++ {
		want, _ := sd.Entry().Get(i)
		got, err := cd.Entry().Get(len(imp) + i)
		if err != nil || got != want {
			return fmt.Errorf("entry %d reads back as %x (%v), the source's is %x", len(imp)+i, got, err, want)
		}
		wt, _ := sd.Transaction(want).Get()
		gt, err := cd.Transaction(want).Get()
		if err != nil || gt != wt {
			return fmt.Errorf("the transaction of entry %x reads back as %x (%v), the source's is %x", want, gt, err, wt)
		}
	}

	r.Accounts++
	r.Copied += int64(n)
	r.Imports += int64(len(imp))
	if len(imp) > 0 {
		r.ImportAccounts++
		if n > 0 {
			r.Shifted = append(r.Shifted, u.String())
		}
	}
	return nil
}
