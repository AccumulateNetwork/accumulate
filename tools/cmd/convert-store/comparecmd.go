// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/bcdb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/leveldb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// compareCmd collects two stores of a partition and compares them record by
// record: a converted store with its source, or a fork with the store it was
// made from (where only the records the fork tool rewrites may differ).
var compareCmd = &cobra.Command{
	Use:   "compare <store A> <store B> <partition>",
	Short: "Compare two stores (LevelDB or BlockchainDB) record by record",
	Args:  cobra.ExactArgs(3),
	Run: func(_ *cobra.Command, args []string) {
		work := flag.Work
		if work == "" {
			work = os.TempDir()
		}
		part := protocol.PartitionUrl(args[2])
		var sets [2]RecordSet
		for i, path := range args[:2] {
			snap := filepath.Join(work, fmt.Sprintf("compare-%d.snapshot", i))
			store, err := openStore(path)
			if err != nil {
				fatalf("open %s: %v", path, err)
			}
			db := database.New(store, nil)
			f, err := os.Create(snap)
			if err != nil {
				fatalf("%v", err)
			}
			_, err = db.Collect(f, part, nil)
			_ = f.Close()
			_ = db.Close()
			if err != nil {
				fatalf("collect %s: %v", path, err)
			}
			sets[i], err = ReadRecordSet(snap)
			_ = os.Remove(snap)
			if err != nil {
				fatalf("%v", err)
			}
		}
		d := CompareRecordSets(sets[0], sets[1])
		fmt.Print(d)
		if !d.Empty() {
			os.Exit(2)
		}
	},
}

// openStore opens a LevelDB store (it has a CURRENT file) or a BlockchainDB
// store.
func openStore(path string) (keyvalue.Beginner, error) {
	if _, err := os.Stat(filepath.Join(path, "CURRENT")); err == nil {
		return leveldb.Open(path)
	}
	db, err := bcdb.Open(path)
	if err != nil {
		return nil, err
	}
	return deepStore{db}, nil
}

// deepStore opens every batch of a BlockchainDB store with BeginDeep. A plain
// batch reads the permanent layer only within the store's window (the last N
// to 2N blocks); a conversion writes the whole history in a few dozen commits,
// so most of it is past the window by the end, and a tool that walks history
// must read deep to see it.
type deepStore struct{ *bcdb.Database }

func (d deepStore) Begin(prefix *record.Key, writable bool) keyvalue.ChangeSet {
	return d.Database.BeginDeep(prefix, writable)
}
