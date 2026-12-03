// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/leveldb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// coverageCmd checks that a collect of a LevelDB store reaches every key the
// store holds (#4655 T3.1): a key the collect does not reach is a record the
// conversion drops, and comparing two collects cannot see it.
var coverageCmd = &cobra.Command{
	Use:   "coverage <leveldb accumulate.db> <partition>",
	Short: "Report the keys of a LevelDB store that a collect does not reach",
	Args:  cobra.ExactArgs(2),
	Run: func(_ *cobra.Command, args []string) {
		r, err := Coverage(args[0], protocol.PartitionUrl(args[1]), flag.Work)
		if r != nil {
			fmt.Print(r)
		}
		if err != nil {
			fatalf("%v", err)
		}
	},
}

// CoverageResult classifies the keys of a store.
type CoverageResult struct {
	Keys      int            // in the store
	Collected int            // also in the collect
	Known     map[string]int // not collected, but recomputed as a local index record of this family
	Unknown   int            // neither
	UnknownSz int64          // bytes of value under the unknown keys
}

func (r *CoverageResult) String() string {
	s := fmt.Sprintf("keys %d: collected %d, local index records %d, unexplained %d (%d bytes)\n", r.Keys, r.Collected, sum(r.Known), r.Unknown, r.UnknownSz)
	for k, n := range r.Known {
		s += fmt.Sprintf("  %-28s %d\n", k, n)
	}
	return s
}

func sum(m map[string]int) int {
	var n int
	for _, v := range m {
		n += v
	}
	return n
}

// Coverage collects the store at src into a snapshot in work and classifies
// every key the store holds: collected, a local index record the restore
// rebuilds (recomputed here from the chains), or unexplained.
func Coverage(src string, partition *url.URL, work string) (*CoverageResult, error) {
	if work == "" {
		work = os.TempDir()
	}
	snap := filepath.Join(work, "coverage.snapshot")
	defer func() { _ = os.Remove(snap) }()

	store, err := leveldb.Open(src)
	if err != nil {
		return nil, err
	}
	db := database.New(store, nil)
	defer func() { _ = db.Close() }()

	f, err := os.Create(snap)
	if err != nil {
		return nil, err
	}
	slog.Info("Collecting", "snapshot", snap)
	_, err = db.Collect(f, partition, nil)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("collect: %w", err)
	}
	collected, err := ReadRecordSet(snap)
	if err != nil {
		return nil, err
	}

	// Local index records a collect leaves out, by family, recomputed from
	// every chain the store holds
	slog.Info("Recomputing the local index records")
	known := map[[32]byte]string{}
	b := db.Begin(false)
	defer b.Discard()
	err = b.ForEachAccount(func(a *database.Account, _ [32]byte) error {
		chains, err := a.Chains().Get()
		if err != nil {
			return err
		}
		for _, m := range chains {
			c, err := a.ChainByName(m.Name)
			if err != nil {
				return err
			}
			in := c.Inner()
			known[in.RestoredAt().Key().Hash()] = "RestoredAt"
			h, err := in.Head().Get()
			if err != nil {
				return err
			}
			for i := int64(0); i < h.Count; i++ {
				known[in.Element(uint64(i)).Key().Hash()] = "Element"
				e, err := in.Entry(i)
				switch {
				case err == nil:
					known[in.ElementIndex(e).Key().Hash()] = "ElementIndex"
				case errors.Is(err, errors.NotFound):
				default:
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("recompute index records: %w", err)
	}

	r := &CoverageResult{Known: map[string]int{}}
	slog.Info("Classifying the store's keys")
	err = store.Begin(nil, false).ForEach(func(k *record.Key, v []byte) error {
		r.Keys++
		h := k.Hash()
		if _, ok := collected[h]; ok {
			r.Collected++
			return nil
		}
		if fam, ok := known[h]; ok {
			r.Known[fam]++
			return nil
		}
		r.Unknown++
		r.UnknownSz += int64(len(v))
		return nil
	})
	return r, err
}
