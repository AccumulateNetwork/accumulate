// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"errors"
	"sync/atomic"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/filter"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/memory"
	accerrors "gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
)

// sidecarStore reads the mainnet sidecar (#4273), a LevelDB of pre-reorg
// records keyed by record key hash, the same layout as a node's
// accumulate.db. It opens the database read-only (it is the only copy) and
// counts the records it serves. It cannot be written or iterated.
//
// It answers only for the kinds of record it is folded in to supply (see
// sidecarSupplies); for any other key it reports not found without reading.
type sidecarStore struct {
	db      *leveldb.DB
	filter  *keyFilter // when given, a key it rules out is not read
	hits    atomic.Int64
	refused atomic.Int64
	ruled   atomic.Int64 // lookups the filter answered
}

// sidecarSupplies reports whether the sidecar may answer for key: a
// message's or transaction's records, named by hash from a chain entry, and a
// chain's mark-point states. Nothing else -- above all no account state: the
// sidecar holds the old partitions' records under the same URLs, and an
// old-era block ledger or account record no leaf binds must not reach the
// converted store. (Collect probes every block height for a block ledger; it
// was those probes, missing in a store with no bloom filter, that made an
// unrestricted overlay crawl.)
func sidecarSupplies(key *record.Key) bool {
	if key.Len() == 0 {
		return false
	}
	switch key.Get(0) {
	case "Message", "Transaction":
		return true
	case "Account":
		for i := 2; i < key.Len(); i++ {
			if key.Get(i) == "States" {
				return true
			}
		}
	}
	return false
}

// openSidecar opens a LevelDB keyed by record key hash read-only: the mainnet
// sidecar, or the Factom transactions from factom-db. The bloom filter option
// lets reads use the filter blocks of tables that carry one (factom-db's do;
// the sidecar's do not, and are read as without it).
func openSidecar(path string) (*sidecarStore, error) {
	db, err := leveldb.OpenFile(path, &opt.Options{ReadOnly: true, ErrorIfMissing: true, Filter: filter.NewBloomFilter(10)})
	if err != nil {
		return nil, err
	}
	return &sidecarStore{db: db}, nil
}

func (s *sidecarStore) Close() error { return s.db.Close() }

func (s *sidecarStore) Begin(prefix *record.Key, writable bool) keyvalue.ChangeSet {
	return memory.NewChangeSet(memory.ChangeSetOptions{
		Prefix: prefix,
		Get: func(key *record.Key) ([]byte, error) {
			if !sidecarSupplies(key) {
				s.refused.Add(1)
				return nil, (*database.NotFoundError)(key)
			}
			h := key.Hash()
			if s.filter != nil && !s.filter.mayHold(h[:]) {
				s.ruled.Add(1)
				return nil, (*database.NotFoundError)(key)
			}
			v, err := s.db.Get(h[:], nil)
			switch {
			case err == nil:
				s.hits.Add(1)
				return v, nil
			case errors.Is(err, leveldb.ErrNotFound):
				return nil, (*database.NotFoundError)(key)
			default:
				return nil, err
			}
		},
		ForEach: func(func(*record.Key, []byte) error) error {
			return accerrors.NotAllowed.With("the sidecar cannot be iterated")
		},
		Commit: func(map[[32]byte]memory.Entry) error {
			return accerrors.NotAllowed.With("the sidecar is read-only")
		},
	})
}
