// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/FactomProject/factomd/common/interfaces"
	"github.com/FactomProject/factomd/common/primitives"
	"github.com/spf13/cobra"
	"gitlab.com/accumulatenetwork/accumulate/internal/database"
	"gitlab.com/accumulatenetwork/accumulate/internal/logging"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/keyvalue/bcdb"
	"gitlab.com/accumulatenetwork/accumulate/pkg/database/merkle"
	"gitlab.com/accumulatenetwork/accumulate/pkg/url"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
	"gitlab.com/accumulatenetwork/accumulate/tools/internal/factom"
)

// Genesis used Factom's factoid transactions only to compute balances (x5,
// into lite token accounts); the transactions themselves were never
// imported. They are carried here, each with its proof against the Factom
// directory block that holds it (protocol.VerifyFactomTokenTransaction),
// by Factom transaction ID, and indexed under the lite token account of
// every Factom address the transaction spends from or pays (#4664). Like the
// data index, neither record is part of an account's hash: the state root
// does not change. Entry-credit records are not carried; a transaction's
// entry-credit purchases are recorded in it but indexed under no account,
// as genesis converted no entry-credit address.

var factomTokensCmd = &cobra.Command{
	Use:   "factom-tokens <factom object dump dir> [converted bcdb store]",
	Short: "Write the Factom factoid transactions, with their proofs, into a converted store, indexed by account; without a store, build and check them only",
	Args:  cobra.RangeArgs(1, 2),
	Run: func(_ *cobra.Command, args []string) {
		start := time.Now()
		ft, err := BuildFactomTokens(args[0])
		if err != nil {
			fatalf("%v", err)
		}
		if len(args) == 1 {
			var idx int
			for _, h := range ft.Accounts {
				idx += len(h)
			}
			fmt.Printf("  factom tokens: %d factoid transactions in %d factoid block inclusions (%d coinbase, %d entry-credit purchases, %d held by a second block too), each proven against its directory blocks; %d index entries in %d lite token accounts; nothing written\n",
				len(ft.Transactions), ft.Inclusions, ft.Coinbase, ft.CreditOuts, ft.Repeats, idx, len(ft.Accounts))
			fmt.Printf("  took %s\n", time.Since(start).Round(time.Second))
			return
		}
		store, err := bcdb.Open(args[1])
		if err != nil {
			fatalf("open %s: %v", args[1], err)
		}
		db := database.New(deepStore{store}, logging.Nop{})
		defer func() { _ = db.Close() }()
		r, err := WriteFactomTokens(db, ft)
		if err != nil {
			fatalf("%v", err)
		}
		fmt.Print(r)
		fmt.Printf("  took %s\n", time.Since(start).Round(time.Second))
	},
}

// FactomTokens is every factoid transaction of a Factom object dump, proven,
// and the per-account index of them.
type FactomTokens struct {
	Transactions []*protocol.FactomTokenTransaction // in Factom order
	Accounts     map[string][][32]byte              // lite token account -> TxIDs, in Factom order
	Inclusions   int                                // factoid block inclusions: more than Transactions by Repeats
	Repeats      int                                // inclusions of a transaction an earlier block holds
	Coinbase     int
	CreditOuts   int
}

// FactomTokensResult reports what WriteFactomTokens wrote.
type FactomTokensResult struct {
	Transactions int
	Repeats      int
	Coinbase     int
	CreditOuts   int
	Accounts     int
	Indexed      int64 // index entries
	Existing     int   // accounts the store holds
}

func (r *FactomTokensResult) String() string {
	return fmt.Sprintf("  factom tokens: %d factoid transactions (%d coinbase, %d entry-credit purchases, %d held by a second block too), each proven against its directory blocks; %d index entries in %d lite token accounts, %d of which the store holds as accounts\n",
		r.Transactions, r.Coinbase, r.CreditOuts, r.Repeats, r.Indexed, r.Accounts, r.Existing)
}

// BuildFactomTokens reads every factoid block of the dump in dir and builds
// each transaction's record, checking each with the same check a reader
// uses.
func BuildFactomTokens(dir string) (*FactomTokens, error) {
	ft := &FactomTokens{Accounts: map[string][][32]byte{}}
	seen := map[[32]byte]int{} // TxID -> position in Transactions

	var (
		dblock     interfaces.IDirectoryBlock
		dblockKMR  [32]byte
		dheader    []byte
		dleaves    []interfaces.IHash
		dfctIndex  int
		dHasFBlock bool
		looseTx    int // transactions the dump holds outside a factoid block
	)
	start := time.Now()
	err := readFactomObjects(dir, func(object any) error {
		switch o := object.(type) {
		case interfaces.IDirectoryBlock:
			if dblock != nil && !dHasFBlock {
				return fmt.Errorf("directory block %d: no factoid block", dblock.GetDatabaseHeight())
			}
			dblock, dHasFBlock = o, false
			kmr, err := o.BuildKeyMerkleRoot()
			if err != nil {
				return err
			}
			dblockKMR = kmr.Fixed()
			dheader, err = o.GetHeader().MarshalBinary()
			if err != nil {
				return err
			}
			dleaves = dleaves[:0]
			dfctIndex = -1
			for i, e := range o.GetDBEntries() {
				b, err := e.MarshalBinary()
				if err != nil {
					return err
				}
				dleaves = append(dleaves, primitives.Sha(b))
				if e.GetChainID().Fixed() == protocol.FactoidChainID {
					dfctIndex = i
				}
			}
			if h := o.GetDatabaseHeight(); h%10_000 == 0 {
				slog.Info("Reading factoid blocks", "height", h, "transactions", len(ft.Transactions), "took", time.Since(start).Round(time.Second))
			}

		case interfaces.IFBlock:
			if dblock == nil || o.GetDatabaseHeight() != dblock.GetDatabaseHeight() {
				return fmt.Errorf("factoid block %d outside its directory block", o.GetDatabaseHeight())
			}
			if dHasFBlock {
				return fmt.Errorf("directory block %d: two factoid blocks", o.GetDatabaseHeight())
			}
			dHasFBlock = true
			if dfctIndex < 0 {
				return fmt.Errorf("directory block %d lists no factoid block", o.GetDatabaseHeight())
			}
			fkmr := o.GetKeyMR()
			if !dblock.GetDBEntries()[dfctIndex].GetKeyMR().IsSameAs(fkmr) {
				return fmt.Errorf("directory block %d lists factoid block %x, not %x", o.GetDatabaseHeight(), dblock.GetDBEntries()[dfctIndex].GetKeyMR().Bytes(), fkmr.Bytes())
			}
			dreceipt := factomReceipt(dleaves, dfctIndex)
			fheader, err := o.MarshalHeader()
			if err != nil {
				return err
			}
			fleaves, txIndex := factoidLeaves(o)
			for i, tx := range o.GetTransactions() {
				t, err := buildFactomTokenTransaction(tx)
				if err != nil {
					return fmt.Errorf("directory block %d transaction %d: %w", o.GetDatabaseHeight(), i, err)
				}
				in := &protocol.FactomBlockInclusion{
					DirectoryBlockHeight: uint64(o.GetDatabaseHeight()),
					DirectoryBlockKeyMR:  dblockKMR,
					FactoidReceipt:       factomReceipt(fleaves, txIndex[i]),
					FactoidBlockHeader:   fheader,
					DirectoryReceipt:     dreceipt,
					DirectoryBlockHeader: dheader,
				}
				if err := protocol.VerifyFactomBlockInclusion(t.Transaction, in); err != nil {
					return fmt.Errorf("directory block %d transaction %x: %w", o.GetDatabaseHeight(), t.TxID, err)
				}
				if j, ok := seen[t.TxID]; ok {
					// The same transaction in a later block: Factom's chain
					// holds a few. It is one transaction, included twice
					prev := ft.Transactions[j]
					if !bytes.Equal(prev.Transaction, t.Transaction) {
						return fmt.Errorf("directory block %d: transaction %x differs from the one at directory block %d", o.GetDatabaseHeight(), t.TxID, prev.Inclusions[0].DirectoryBlockHeight)
					}
					prev.Inclusions = append(prev.Inclusions, in)
					ft.Repeats++
					t = prev
				} else {
					t.Inclusions = []*protocol.FactomBlockInclusion{in}
					seen[t.TxID] = len(ft.Transactions)
					ft.Transactions = append(ft.Transactions, t)
					if len(t.Inputs) == 0 {
						ft.Coinbase++
					}
					ft.CreditOuts += len(t.CreditOutputs)
				}
				ft.Inclusions++

				// Each account once per transaction, in input then output order
				done := map[string]bool{}
				for _, a := range append(append([]*protocol.FactomTokenAmount{}, t.Inputs...), t.Outputs...) {
					k := a.Account.String()
					if done[k] {
						continue
					}
					done[k] = true
					ft.Accounts[k] = append(ft.Accounts[k], t.TxID)
				}
			}

		case interfaces.ITransaction:
			looseTx++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if dblock != nil && !dHasFBlock {
		return nil, fmt.Errorf("directory block %d: no factoid block", dblock.GetDatabaseHeight())
	}
	if looseTx != 0 && looseTx != ft.Inclusions {
		return nil, fmt.Errorf("the dump holds %d transactions outside factoid blocks and %d in them", looseTx, ft.Inclusions)
	}
	slog.Info("Read factoid blocks", "transactions", len(ft.Transactions), "accounts", len(ft.Accounts), "took", time.Since(start).Round(time.Second))
	return ft, nil
}

// readFactomObjects calls fn with every object of the dump in dir, file by
// file in height order, as readFactomDump reads it: a repeated file is
// skipped, a gap is an error.
func readFactomObjects(dir string, fn func(object any) error) error {
	files, err := factomDumpFiles(dir)
	if err != nil {
		return err
	}
	next := 0
	for _, f := range files {
		input, err := os.ReadFile(f.path)
		if err != nil {
			return err
		}
		first, skip := true, false
		var ferr error
		err = factom.ReadObjectFile(input, logging.Nop{}, func(_ *factom.Header, object interface{}) {
			if skip || ferr != nil {
				return
			}
			if d, ok := object.(interfaces.IDirectoryBlock); ok {
				h := int(d.GetDatabaseHeight())
				if first && h < next {
					skip = true
					return
				}
				first = false
				if h != next {
					ferr = fmt.Errorf("%s: directory block %d follows %d", f.name, h, next-1)
					return
				}
				next = h + 1
			}
			ferr = fn(object)
		})
		if err == nil {
			err = ferr
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", f.name, err)
		}
	}
	return nil
}

// factoidLeaves is the leaves of a factoid block's body Merkle tree, as
// FBlock.GetBodyMR builds them, minute markers included, and the leaf of
// each transaction.
func factoidLeaves(b interfaces.IFBlock) ([]interfaces.IHash, []int) {
	eop := b.GetEndOfPeriod()
	txs := b.GetTransactions()
	leaves := make([]interfaces.IHash, 0, len(txs)+len(eop))
	index := make([]int, len(txs))
	marker := 0
	for i, tx := range txs {
		for marker < len(eop) && i != 0 && i == eop[marker] {
			marker++
			leaves = append(leaves, primitives.Sha([]byte{0}))
		}
		index[i] = len(leaves)
		leaves = append(leaves, tx.GetHash())
	}
	for marker < len(eop) {
		marker++
		leaves = append(leaves, primitives.Sha([]byte{0}))
	}
	return leaves, index
}

// factomReceipt proves leaf i against the root of Factom's Merkle tree over
// leaves (primitives.BuildMerkleTreeStore: an odd node is paired with
// itself).
func factomReceipt(leaves []interfaces.IHash, i int) *merkle.Receipt {
	r := new(merkle.Receipt)
	r.Start = leaves[i].Bytes()
	r.StartIndex = int64(i)
	r.End = r.Start
	r.EndIndex = r.StartIndex
	level := make([][32]byte, len(leaves))
	for j, h := range leaves {
		level[j] = h.Fixed()
	}
	for len(level) > 1 {
		sib := i ^ 1
		if sib == len(level) {
			sib = i
		}
		r.Entries = append(r.Entries, &merkle.ReceiptEntry{Right: i%2 == 0, Hash: append([]byte(nil), level[sib][:]...)})
		next := make([][32]byte, (len(level)+1)/2)
		for j := range next {
			l, rt := level[2*j], level[2*j]
			if 2*j+1 < len(level) {
				rt = level[2*j+1]
			}
			next[j] = sha256.Sum256(append(l[:], rt[:]...))
		}
		level, i = next, i/2
	}
	r.Anchor = append([]byte(nil), level[0][:]...)
	return r
}

// buildFactomTokenTransaction is a factoid transaction's record without its
// proof.
func buildFactomTokenTransaction(tx interfaces.ITransaction) (*protocol.FactomTokenTransaction, error) {
	b, err := tx.MarshalBinary()
	if err != nil {
		return nil, err
	}
	t := new(protocol.FactomTokenTransaction)
	t.TxID = tx.GetSigHash().Fixed()
	t.Transaction = b
	t.Timestamp = tx.GetTimestamp().GetTimeMilliUInt64()
	fct := func(a interfaces.ITransAddress) (*protocol.FactomTokenAmount, error) {
		u, err := protocol.LiteTokenAddressFromHash(a.GetAddress().Bytes(), protocol.ACME)
		if err != nil {
			return nil, err
		}
		return &protocol.FactomTokenAmount{Address: primitives.ConvertFctAddressToUserStr(a.GetAddress()), Account: u, Amount: a.GetAmount()}, nil
	}
	for _, a := range tx.GetInputs() {
		v, err := fct(a)
		if err != nil {
			return nil, err
		}
		t.Inputs = append(t.Inputs, v)
	}
	for _, a := range tx.GetOutputs() {
		v, err := fct(a)
		if err != nil {
			return nil, err
		}
		t.Outputs = append(t.Outputs, v)
	}
	for _, a := range tx.GetECOutputs() {
		t.CreditOutputs = append(t.CreditOutputs, &protocol.FactomTokenAmount{Address: primitives.ConvertECAddressToUserStr(a.GetAddress()), Amount: a.GetAmount()})
	}
	return t, nil
}

// factomTokensBatch is how many records are written per commit.
const factomTokensBatch = 20_000

// WriteFactomTokens writes every transaction record and every account's
// index into db, then reads them back. An account's index must be empty
// before: it is written whole, here.
func WriteFactomTokens(db *database.Database, ft *FactomTokens) (*FactomTokensResult, error) {
	r := &FactomTokensResult{Transactions: len(ft.Transactions), Repeats: ft.Repeats, Coinbase: ft.Coinbase, CreditOuts: ft.CreditOuts, Accounts: len(ft.Accounts)}

	accounts := make([]string, 0, len(ft.Accounts))
	for a := range ft.Accounts {
		accounts = append(accounts, a)
	}
	sort.Strings(accounts)

	// The indexes must be empty
	b := db.Begin(false)
	for _, a := range accounts {
		u := url.MustParse(a)
		if n, err := b.Account(u).FactomTokens().Count(); err != nil {
			b.Discard()
			return nil, err
		} else if n != 0 {
			b.Discard()
			return nil, fmt.Errorf("%v already holds a Factom token index of %d entries", u, n)
		}
		if _, err := b.Account(u).Main().Get(); err == nil {
			r.Existing++
		}
	}
	b.Discard()

	b = db.Begin(true)
	defer func() { b.Discard() }()
	pending := 0
	flush := func() error {
		pending++
		if pending < factomTokensBatch {
			return nil
		}
		pending = 0
		if err := b.Commit(); err != nil {
			return err
		}
		b = db.Begin(true)
		return nil
	}
	for i, t := range ft.Transactions {
		if i%100_000 == 0 {
			slog.Info("Writing Factom token transactions", "done", i, "of", len(ft.Transactions))
		}
		if err := b.FactomTransaction(t.TxID).Main().Put(t); err != nil {
			return nil, err
		}
		if err := flush(); err != nil {
			return nil, err
		}
	}
	for _, a := range accounts {
		u := url.MustParse(a)
		for _, h := range ft.Accounts[a] {
			if err := b.Account(u).FactomTokens().Put(h); err != nil {
				return nil, err
			}
			r.Indexed++
			if err := flush(); err != nil {
				return nil, err
			}
		}
	}
	if err := b.Commit(); err != nil {
		return nil, err
	}

	// Read back
	slog.Info("Reading back Factom token transactions")
	b = db.Begin(false)
	for i, t := range ft.Transactions {
		if i%factomTokensBatch == factomTokensBatch-1 {
			b.Discard()
			b = db.Begin(false)
		}
		got, err := b.FactomTransaction(t.TxID).Main().Get()
		if err != nil {
			return nil, fmt.Errorf("read back %x: %w", t.TxID, err)
		}
		if !got.Equal(t) {
			return nil, fmt.Errorf("read back %x: differs", t.TxID)
		}
	}
	for _, a := range accounts {
		u := url.MustParse(a)
		want := ft.Accounts[a]
		c := b.Account(u).FactomTokens()
		n, err := c.Count()
		if err != nil {
			return nil, err
		}
		if n != len(want) {
			return nil, fmt.Errorf("%v: wrote %d index entries, read back %d", u, len(want), n)
		}
		for i, h := range want {
			got, err := c.Get(i)
			if err != nil || got != h {
				return nil, fmt.Errorf("%v: index entry %d reads back as %x (%v), not %x", u, i, got, err, h)
			}
		}
	}
	b.Discard()
	return r, nil
}

var factomShowCmd = &cobra.Command{
	Use:   "factom-show <bcdb store> <lite token account | FA address | Factom transaction ID>",
	Short: "Print the Factom factoid transactions a converted store holds for an account, or one by ID, checking each proof",
	Args:  cobra.ExactArgs(2),
	Run: func(_ *cobra.Command, args []string) {
		store, err := bcdb.Open(args[0])
		if err != nil {
			fatalf("open %s: %v", args[0], err)
		}
		db := database.New(deepStore{store}, logging.Nop{})
		defer func() { _ = db.Close() }()
		b := db.Begin(false)
		defer b.Discard()

		show := func(i int, h [32]byte) {
			t, err := b.FactomTransaction(h).Main().Get()
			if err != nil {
				fatalf("transaction %x: %v", h, err)
			}
			check := "proof OK"
			if err := protocol.VerifyFactomTokenTransaction(t); err != nil {
				check = "PROOF FAILS: " + err.Error()
			}
			js, err := json.MarshalIndent(t, "", "  ")
			if err != nil {
				fatalf("%v", err)
			}
			if i >= 0 {
				fmt.Printf("# %d: %x, %s\n", i, h, check)
			} else {
				fmt.Printf("# %x, %s\n", h, check)
			}
			fmt.Println(string(js))
		}

		arg := args[1]
		if h, err := hex.DecodeString(arg); err == nil && len(h) == 32 {
			show(-1, [32]byte(h))
			return
		}
		var u *url.URL
		if strings.HasPrefix(arg, "FA") {
			u, err = protocol.GetLiteAccountFromFactoidAddress(arg)
		} else {
			u, err = url.Parse(arg)
		}
		if err != nil {
			fatalf("%s: %v", arg, err)
		}
		c := b.Account(u).FactomTokens()
		n, err := c.Count()
		if err != nil {
			fatalf("%v: %v", u, err)
		}
		fmt.Printf("# %v: %d Factom token transactions\n", u, n)
		for i := 0; i < n; i++ {
			h, err := c.Get(i)
			if err != nil {
				fatalf("%v entry %d: %v", u, i, err)
			}
			show(i, h)
		}
	},
}
