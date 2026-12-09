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
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/FactomProject/factomd/common/interfaces"
	"github.com/spf13/cobra"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/leveldb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"gitlab.com/accumulatenetwork/accumulate/tools/internal/factom"
)

// Mainnet's genesis imported the Factom chains into lite data accounts: each
// account's main chain names one WriteData transaction per Factom entry, but
// genesis wrote only the chains, so no node holds those transactions (see
// CollectOptions.CountGenesisImports). They are rebuilt here from a Factom
// object dump exactly as the import built them (tools/cmd/_factom convert
// entries), into a LevelDB with the sidecar's layout, which conversion folds
// in with --factom. Collect takes a message only when its content hashes to
// the hash the chain names, so what the dump holds beyond the chains, or
// differs from them in, never reaches the converted store.
//
// A rebuilt transaction is its WriteData (principal the chain's lite data
// account, the entry's Factom block position as metadata), and its status:
// delivered, with the entry hash as its result.

var factomDBCmd = &cobra.Command{
	Use:   "factom-db <factom object dump dir> <new leveldb>",
	Short: "Rebuild the Factom entries' transactions that genesis imported, for --factom",
	Args:  cobra.ExactArgs(2),
	Run: func(_ *cobra.Command, args []string) {
		dir, out := args[0], args[1]
		if _, err := os.Stat(out); err == nil {
			fatalf("%s exists", out)
		}
		start := time.Now()
		n, err := buildFactomDB(dir, out, func(file string, n int) {
			fmt.Fprintf(os.Stderr, "%s: %d transactions so far, %s\n", file, n, time.Since(start).Round(time.Second))
		})
		if err != nil {
			fatalf("%v", err)
		}
		fmt.Printf("%d transactions from %s in %s\n", n, dir, time.Since(start).Round(time.Second))
	},
}

// factomTransaction is a Factom entry rebuilt as the transaction the import
// made of it.
type factomTransaction struct {
	Transaction *protocol.Transaction
	Status      *protocol.TransactionStatus
}

// rebuildFactomEntry builds the transaction and status the import made of a
// Factom entry.
func rebuildFactomEntry(entry interfaces.IEntry, md *factom.EntryMetadata) (*factomTransaction, error) {
	chainId := entry.GetChainID().Fixed()
	address, err := protocol.LiteDataAddress(chainId[:])
	if err != nil {
		return nil, err
	}
	data := factom.ConvertEntry(entry).Wrap()
	entryHash, err := protocol.ComputeFactomEntryHashForAccount(chainId[:], data.GetData())
	if err != nil {
		return nil, err
	}

	txn := new(protocol.Transaction)
	txn.Header.Principal = address
	txn.Body = &protocol.WriteData{Entry: data}
	txn.Header.Metadata, err = md.MarshalBinary()
	if err != nil {
		return nil, err
	}

	result := new(protocol.WriteDataResult)
	result.AccountID = chainId[:]
	result.AccountUrl = address
	result.EntryHash = *(*[32]byte)(entryHash)

	status := new(protocol.TransactionStatus)
	status.TxID = txn.ID()
	status.Code = errors.Delivered
	status.Result = result
	return &factomTransaction{txn, status}, nil
}

// put writes the transaction and its status.
func (t *factomTransaction) put(b *database.Batch) error {
	h := t.Transaction.ID().Hash()
	err := b.Message(h).Main().Put(&messaging.TransactionMessage{Transaction: t.Transaction})
	if err != nil {
		return err
	}
	return b.Transaction2(h).Status().Put(t.Status)
}

var objectFileRE = regexp.MustCompile(`^objects-(\d+)\.dat$`)

// factomDumpFile is an object file of a Factom object dump.
type factomDumpFile struct {
	name, path string
	height     int
}

// factomDumpFiles lists the object files of the dump in dir, in height
// order.
func factomDumpFiles(dir string) ([]factomDumpFile, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []factomDumpFile
	for _, e := range ents {
		m := objectFileRE.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		h, _ := strconv.Atoi(m[1])
		files = append(files, factomDumpFile{e.Name(), filepath.Join(dir, e.Name()), h})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].height < files[j].height })
	if len(files) == 0 {
		return nil, fmt.Errorf("no object files in %s", dir)
	}
	return files, nil
}

// readFactomDump calls fn with each entry of the object dump in dir, with
// the metadata the import gave it, file by file in height order. A file that
// starts at a height already read (a copy of an earlier file) is skipped; a
// gap in the heights is an error.
func readFactomDump(dir string, fn func(file string, entry interfaces.IEntry, md *factom.EntryMetadata) error, done func(file string)) error {
	files, err := factomDumpFiles(dir)
	if err != nil {
		return err
	}

	next := 0 // the next directory block height expected
	for _, f := range files {
		input, err := os.ReadFile(f.path)
		if err != nil {
			return err
		}
		var (
			first        = true
			skip         bool
			dblock       interfaces.IHash
			eblock       interfaces.IHash
			dblockHeight uint32
			eblockSeq    uint32
			eblockChain  [32]byte
			ebEntryIndex = map[[32]byte]int{}
			ferr         error
		)
		err = factom.ReadObjectFile(input, logging.Nop{}, func(_ *factom.Header, object interface{}) {
			if skip || ferr != nil {
				return
			}
			switch object := object.(type) {
			case interfaces.IDirectoryBlock:
				h := int(object.GetDatabaseHeight())
				if first && h < next {
					fmt.Fprintf(os.Stderr, "%s starts at directory block %d, already read: skipped\n", f.name, h)
					skip = true
					return
				}
				first = false
				if h != next {
					ferr = fmt.Errorf("%s: directory block %d follows %d", f.name, h, next-1)
					return
				}
				next = h + 1
				dblock = object.GetKeyMR()
				dblockHeight = object.GetDatabaseHeight()

			case interfaces.IEntryBlock:
				if object.GetDatabaseHeight() != dblockHeight {
					ferr = fmt.Errorf("%s: entry block at %d in directory block %d", f.name, object.GetDatabaseHeight(), dblockHeight)
					return
				}
				eblockChain = object.GetChainID().Fixed()
				eblockSeq = object.GetHeader().GetEBSequence()
				eblock, ferr = object.KeyMR()
				clear(ebEntryIndex)
				for i, e := range object.GetBody().GetEBEntries() {
					ebEntryIndex[e.Fixed()] = i
				}

			case interfaces.IEntry:
				if object.GetChainID().Fixed() != eblockChain {
					ferr = fmt.Errorf("%s: an entry of chain %x in an entry block of %x", f.name, object.GetChainID().Fixed(), eblockChain)
					return
				}
				// As the import did, an entry its entry block does not list
				// is passed over
				index, ok := ebEntryIndex[object.GetHash().Fixed()]
				if !ok {
					return
				}
				md := new(factom.EntryMetadata)
				md.DBlockHeight = uint64(dblockHeight)
				md.DBlockKeyMR = dblock.Fixed()
				md.EBlockSequenceNumber = uint64(eblockSeq)
				md.EBlockKeyMR = eblock.Fixed()
				md.EntryIndex = uint64(index)
				ferr = fn(f.name, object, md)
			}
		})
		if err == nil {
			err = ferr
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", f.name, err)
		}
		if done != nil && !skip {
			done(f.name)
		}
	}
	return nil
}

// factomBatchSize is how many transactions are written per commit.
const factomBatchSize = 20000

// buildFactomDB writes the transaction and status rebuilt from every entry of
// the dump in dir to a new LevelDB at out, keyed as a node's store is.
func buildFactomDB(dir, out string, progress func(file string, n int)) (int, error) {
	store, err := leveldb.Open(out)
	if err != nil {
		return 0, err
	}
	db := database.New(store, logging.Nop{})
	defer func() { _ = db.Close() }()

	var n, pending int
	b := db.Begin(true)
	defer func() { b.Discard() }()
	err = readFactomDump(dir, func(_ string, entry interfaces.IEntry, md *factom.EntryMetadata) error {
		t, err := rebuildFactomEntry(entry, md)
		if err != nil {
			return err
		}
		if err := t.put(b); err != nil {
			return err
		}
		n++
		pending++
		if pending < factomBatchSize {
			return nil
		}
		pending = 0
		if err := b.Commit(); err != nil {
			return err
		}
		b = db.Begin(true)
		return nil
	}, func(file string) {
		if progress != nil {
			progress(file, n)
		}
	})
	if err != nil {
		return n, err
	}
	return n, b.Commit()
}
