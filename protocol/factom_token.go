// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package protocol

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// FactoidChainID is the chain ID under which a Factom directory block lists
// its factoid block.
var FactoidChainID = [32]byte{31: 0x0f}

// The parts of the Factom block headers a FactomTokenTransaction's proof
// reads.
const (
	factoidHeaderBodyMR     = 32  // after the factoid chain ID
	factoidHeaderDBHeight   = 136 // after the chain ID, body MR, previous KeyMR and ledger KeyMR, and the exchange rate
	directoryHeaderBodyMR   = 5   // after the version and network ID
	directoryHeaderDBHeight = 105 // after the body MR, previous KeyMR, previous full hash and timestamp
	directoryHeaderLen      = 113
)

// VerifyFactomTokenTransaction checks every inclusion of t's transaction:
// see VerifyFactomBlockInclusion. It does not parse the transaction, so it
// does not check TxID or the fields derived from Transaction: those need
// Factom's serialization, and are checked where the record is built.
func VerifyFactomTokenTransaction(t *FactomTokenTransaction) error {
	if len(t.Inclusions) == 0 {
		return fmt.Errorf("no inclusion")
	}
	for i, in := range t.Inclusions {
		if err := VerifyFactomBlockInclusion(t.Transaction, in); err != nil {
			return fmt.Errorf("inclusion %d (directory block %d): %w", i, in.DirectoryBlockHeight, err)
		}
	}
	return nil
}

// VerifyFactomBlockInclusion checks that the transaction is in the factoid
// block t's header describes, that the directory block t's header describes
// lists that factoid block, and that the directory block's KeyMR and height
// are the ones t names.
func VerifyFactomBlockInclusion(transaction []byte, t *FactomBlockInclusion) error {
	if t.FactoidReceipt == nil || t.DirectoryReceipt == nil {
		return fmt.Errorf("missing receipt")
	}

	// The transaction, in the factoid block's body
	h := sha256.Sum256(transaction)
	if !bytes.Equal(t.FactoidReceipt.Start, h[:]) {
		return fmt.Errorf("the factoid receipt does not start at the transaction")
	}
	if !t.FactoidReceipt.Validate(nil) {
		return fmt.Errorf("the factoid receipt is invalid")
	}

	// The factoid block's header names that body, and the directory block
	fh := t.FactoidBlockHeader
	if len(fh) < factoidHeaderDBHeight+4 {
		return fmt.Errorf("the factoid block header is %d bytes", len(fh))
	}
	if !bytes.Equal(fh[:32], FactoidChainID[:]) {
		return fmt.Errorf("the factoid block header is not of the factoid chain")
	}
	if !bytes.Equal(fh[factoidHeaderBodyMR:factoidHeaderBodyMR+32], t.FactoidReceipt.Anchor) {
		return fmt.Errorf("the factoid receipt does not end at the factoid block's body")
	}
	if height := binary.BigEndian.Uint32(fh[factoidHeaderDBHeight:]); uint64(height) != t.DirectoryBlockHeight {
		return fmt.Errorf("the factoid block is of directory block %d, not %d", height, t.DirectoryBlockHeight)
	}
	fkmr := factomKeyMR(fh, t.FactoidReceipt.Anchor)

	// The factoid block, in the directory block's body
	leaf := sha256.Sum256(append(FactoidChainID[:], fkmr[:]...))
	if !bytes.Equal(t.DirectoryReceipt.Start, leaf[:]) {
		return fmt.Errorf("the directory receipt does not start at the factoid block")
	}
	if !t.DirectoryReceipt.Validate(nil) {
		return fmt.Errorf("the directory receipt is invalid")
	}

	// The directory block's header names that body, and the height
	dh := t.DirectoryBlockHeader
	if len(dh) != directoryHeaderLen {
		return fmt.Errorf("the directory block header is %d bytes", len(dh))
	}
	if !bytes.Equal(dh[directoryHeaderBodyMR:directoryHeaderBodyMR+32], t.DirectoryReceipt.Anchor) {
		return fmt.Errorf("the directory receipt does not end at the directory block's body")
	}
	if height := binary.BigEndian.Uint32(dh[directoryHeaderDBHeight:]); uint64(height) != t.DirectoryBlockHeight {
		return fmt.Errorf("the directory block header is of height %d, not %d", height, t.DirectoryBlockHeight)
	}
	if dkmr := factomKeyMR(dh, t.DirectoryReceipt.Anchor); dkmr != t.DirectoryBlockKeyMR {
		return fmt.Errorf("the directory block's KeyMR is %x, not %x", dkmr, t.DirectoryBlockKeyMR)
	}
	return nil
}

// factomKeyMR is a Factom block's KeyMR: sha256(sha256(header) || body MR).
func factomKeyMR(header, bodyMR []byte) [32]byte {
	hh := sha256.Sum256(header)
	return sha256.Sum256(append(hh[:], bodyMR...))
}
