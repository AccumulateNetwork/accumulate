// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package bcdb

import (
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/record"
)

// BlockchainDB has two layers and the caller is meant to say which one
// a record belongs to.  The permanent layer is append-only: its sealed
// segments partition the key space, which is what lets a peer sync by
// copying files rather than replaying records.  The dynamic layer
// allows overwrites and is compacted to reclaim what they orphan.
//
// KV2.Put discovers the layer instead -- look in Dyna, look in Perm,
// and migrate the key if Perm holds it with a different value.  That
// puts every mutable record in the permanent layer on its first write
// and only notices on the second, so a measurement of "how much
// permanent data gets rewritten" measures the adapter rather than
// Accumulate.  isWriteOnce is what replaces that guess.
//
// # What decides it
//
// Mutability is a property of the record, which is to say of the last
// name in its key path -- not of whether a hash appears in the key.
// Transaction(Hash).Main and Transaction(Hash).Status share the hash
// and disagree: the transaction is what the hash is of, so it cannot
// change, while its status is the record of what has happened to it
// since.
//
// The rules below are therefore written as suffixes of the path, never
// as its whole shape.  A key reaches the store already prefixed by
// whatever the batch was opened with, and the same chain records appear
// under a dozen different chains; matching the tail is what makes one
// rule cover all of them.
//
// # Getting it wrong
//
// The two directions are not symmetric.  Calling a mutable record
// write-once is caught: the permanent layer refuses to overwrite, so
// the first time the record changes the store says so.  Calling a
// write-once record mutable is silent -- it costs space and denies that
// data the file-copy sync path, and nothing complains.
//
// So the store's refusal is the test, and this package treats it as a
// finding rather than a failure: a conflict is counted against the
// key's shape, the write goes to the dynamic layer, and the shape
// names itself in the report.  See Database.putRouted.
//
// # The classification
//
//	Write-once                        Mutable
//	----------                        -------
//	Message(H).Main                   Account(U).Main
//	Transaction(H).Main               Transaction(H).Status
//	<chain>.Element(I)                Account(U).Url (written once; see below)
//	<chain>.Intermediate(I,H)
//	<chain>.ElementIndex(H)           Account(U).Pending, .Directory, .Chains
//	                                  <chain>.Head
//	                                  BPT nodes and BPT.Root
//	<chain>.States(I)                 every set and counted collection
//	Account(U).Data.Entry(I)          Account(U).Data.Entry (the count)
//	SystemData(P).SyntheticIndexIndex(B)   Account(U).Data.Transaction(H)
//	Summary(H).Main (BSN)             Events, Log blocks
//	Account(U).BlockLedger(I)
//	FactomTransaction(H).Main
//	Account(U).FactomTokens(I)
//
// Anything not named here is treated as mutable, which is the direction
// that fails quietly rather than loudly.
func isWriteOnce(k *record.Key) bool {
	last, prev, trailing := tail(k)
	switch last {
	case "ElementIndex":
		// ElementIndex(H) is where entry H landed -- but the index names
		// the position a hash was LAST written at (database.md, "Chains
		// are logs"), and two chains receive a hash more than once by
		// construction: a root chain takes equal anchors from equal
		// chains, and a signature chain records every signature message
		// as it arrived. On those the index is rewritten, so it is
		// mutable; on every other chain the writer appends each hash
		// once and the index is written once.
		//
		// Anchoring the BPT chain into the root chain (#4272) is what
		// made the root chain's repeats reachable in the simulator, and
		// the misroute check caught the classification rather than the
		// write (TestSimulatorRouting).
		return trailing == 1 && !chainRepeats(prev)

	case "Intermediate":
		// <chain>.Intermediate(I, H) is the pair the cascade combined at
		// height H when element I was added -- a fact about a position in
		// the log, fixed the moment it was written, like Element below
		// (#4263).
		return trailing == 2

	case "Element":
		// A merkle chain is a log.  Element(I) is the I'th entry: a fact
		// about a position in the log, which does not move.  Head is the
		// log's current end and is excluded by requiring the parameter.
		return trailing == 1
	case "States":
		// States(I) is the mark point covering I: the merkle state every
		// later state of the chain is computed FROM.  Written once, like
		// Url below, and read by every receipt the chain ever builds --
		// a receipt over a slow chain (the Directory's root chain, an
		// anchor chain at one entry a block) reaches for a mark point
		// written hundreds of blocks ago.  Behind the window that read is
		// "absent", and the chain code used to take absent for a
		// truncated chain and rebuild from an empty state: from soak
		// 20260905T032333Z on, every Directory anchor carried receipts to
		// a root no BVN held, every BVN rejected them, and nothing was
		// dispatched for hours.  Mark points are state, not history.
		return false

	case "Main":
		// A message, a transaction, a block summary (BSN) and a Factom
		// token transaction are named by the hash of their own content; an
		// account is named by its URL and its main state is what changes.
		return trailing == 0 && (prev == "Message" || prev == "Transaction" || prev == "Summary" || prev == "FactomTransaction")

	case "Url":
		// An account's URL is written once and never changes -- and it
		// still belongs in the DYNAMIC layer, because placement decides
		// read cost as well as write cost.
		//
		// The permanent layer is read through a window: Get stops at N
		// blocks and anything older is answered by GetDeep, which walks
		// history.  A record written once when the account is created
		// and then read every time the executor touches that account is
		// the worst case for that window -- it ages out almost at once,
		// and every read afterwards is a history walk, forever.
		//
		// Measured, in run 20260901T054802Z: Account.(url).Url was 96,303
		// of the deep fallbacks over 200 commits on EVERY BVN engine,
		// ~482 history walks a block, and the only shape falling back
		// there at all.
		//
		// The cost of calling it mutable is the one this file's header
		// names: space, and no file-copy sync path for that record.  It
		// is worth paying for a record the executor reads constantly.
		return false

	case "Entry":
		// Data.Entry is a counted collection: Entry(I) is the I'th
		// entry of a data account and Entry alone is the count, which
		// changes with every entry.
		//
		// Data.Transaction(H) -- which transaction wrote entry H -- is
		// NOT here, though it looks the same.  The index is written
		// unconditionally (internal/database/indexing/account.go), and
		// nothing stops the same entry being written to the same
		// account by a second transaction, which rewrites H with that
		// transaction's hash (#4174).
		return trailing == 1 && prev == "Data"

	case "FactomTokens":
		// Account(U).FactomTokens(I): the I'th Factom token transaction of
		// the account, written once by conversion (#4664); FactomTokens
		// alone is the count.
		return trailing == 1 && prev == "Account"

	case "SyntheticIndexIndex":
		// Which synthetic index chain entry covers a given block.
		return trailing == 1

	case "BlockLedger":
		// Account(ledger).BlockLedger(I): one record per non-empty block,
		// written once (executor spec, "The block ledger").
		return trailing == 1 && prev == "Account"
	}

	return false
}

// tail reports the last string element of k, the string element before
// it, and how many elements follow the last string.
//
// A record key alternates names and parameters -- ("Account", url,
// "MainChain", "Element", 5) -- so the last name is the record and what
// follows it is that record's parameters.  Walking back from the end
// finds both without allocating, which matters because this is on the
// write path.
func tail(k *record.Key) (last, prev string, trailing int) {
	if k == nil {
		return "", "", 0
	}
	i := k.Len() - 1
	for ; i >= 0; i-- {
		if s, ok := k.Get(i).(string); ok {
			last = s
			break
		}
		trailing++
	}
	for i--; i >= 0; i-- {
		if s, ok := k.Get(i).(string); ok {
			prev = s
			break
		}
	}
	return last, prev, trailing
}

// chainRepeats reports whether a chain receives the same hash more than once
// by construction (database.md, "Chains are logs"). Only these two do; a
// duplicate on any other chain is the writer's bug, not the chain's to
// absorb, and its element index is written once.
func chainRepeats(chain string) bool {
	switch chain {
	case "RootChain", "SignatureChain":
		return true
	}
	return false
}

// isPositional reports whether k names a record a chain writes once at a
// position its head accounts for -- Element(i), Intermediate(i, h) -- which
// a reader asks for only when the head says it exists. Such a record is
// never legitimately absent, so a shallow miss on it is the window, and the
// adapter reads history for it (database.go, getCurrent; #4507).
func isPositional(k *record.Key) bool {
	last, _, trailing := tail(k)
	switch last {
	case "Element":
		return trailing == 1
	case "Intermediate":
		return trailing == 2
	}
	return false
}
