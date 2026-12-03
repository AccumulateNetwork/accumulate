// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package database

import (
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// getBlockLedgerKeys enumerates the block ledger records of a system ledger
// account, from genesis to the ledger's height, so snapshots carry them. Only
// the system ledger holds them; any other account has none.
func (c *Account) getBlockLedgerKeys() ([]accountBlockLedgerKey, error) {
	main, err := c.Main().Get()
	switch {
	case errors.Is(err, errors.NotFound):
		return nil, nil
	case err != nil:
		return nil, errors.UnknownError.Wrap(err)
	}
	ledger, ok := main.(*protocol.SystemLedger)
	if !ok {
		return nil, nil
	}
	// Probe each height with a record that is not cached in the account:
	// BlockLedger(i) would keep one per height probed, found or not, and a
	// ledger tens of millions of blocks high (mainnet's, #4655) then holds
	// tens of GB. A record the account already holds is read from it, so a
	// batch sees its own writes.
	var keys []accountBlockLedgerKey
	for i := uint64(protocol.GenesisBlock); i <= ledger.Index; i++ {
		k := accountBlockLedgerKey{Index: i}
		v, ok := c.blockLedger[k.ForMap()]
		if !ok {
			v = c.newBlockLedger(k)
		}
		_, err := v.Get()
		switch {
		case errors.Is(err, errors.NotFound):
			continue // an empty block has no ledger
		case err != nil:
			return nil, errors.UnknownError.Wrap(err)
		}
		keys = append(keys, k)
	}
	return keys, nil
}
