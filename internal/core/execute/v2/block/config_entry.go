// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package block

import (
	"bytes"
	"encoding/json"

	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/encoding"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// checkConfigEntry refuses an entry for the oracle, globals, network or routing
// account that is not a double-hash entry of exactly one record, or whose
// record is not the canonical encoding of the value it holds. A light client
// then needs to accept only that one form.
//
// Decoding keeps fields and bytes it does not know, and encoding writes them
// back, so re-encoding the decoded value does not show them. The value is
// rebuilt from its JSON instead, which carries only the fields it defines,
// except that some types carry unknown trailing bytes as "$epilogue"; a record
// with one at any depth is refused.
func checkConfigEntry(name string, entry protocol.DataEntry) error {
	dh, ok := entry.(*protocol.DoubleHashDataEntry)
	if !ok {
		return errors.BadRequest.WithFormat("want a %v entry, got %v", protocol.DataEntryTypeDoubleHash, entry.Type())
	}
	if len(dh.Data) != 1 {
		return errors.BadRequest.WithFormat("want 1 record, got %d", len(dh.Data))
	}

	var newValue func() encoding.BinaryValue
	switch name {
	case protocol.Oracle:
		newValue = func() encoding.BinaryValue { return new(protocol.AcmeOracle) }
	case protocol.Globals:
		newValue = func() encoding.BinaryValue { return new(protocol.NetworkGlobals) }
	case protocol.Network:
		newValue = func() encoding.BinaryValue { return new(protocol.NetworkDefinition) }
	case protocol.Routing:
		newValue = func() encoding.BinaryValue { return new(protocol.RoutingTable) }
	default:
		return errors.InternalError.WithFormat("%s is not a config account", name)
	}

	decoded := newValue()
	err := decoded.UnmarshalBinary(dh.Data[0])
	if err != nil {
		return errors.BadRequest.WithFormat("decode record: %w", err)
	}
	j, err := json.Marshal(decoded)
	if err != nil {
		return errors.BadRequest.WithFormat("encode record: %w", err)
	}
	var generic any
	err = json.Unmarshal(j, &generic)
	if err != nil {
		return errors.BadRequest.WithFormat("decode record: %w", err)
	}
	if hasEpilogue(generic) {
		return errors.BadRequest.With("record carries fields or bytes its type does not define")
	}
	rebuilt := newValue()
	err = json.Unmarshal(j, rebuilt)
	if err != nil {
		return errors.BadRequest.WithFormat("decode record: %w", err)
	}
	canonical, err := rebuilt.MarshalBinary()
	if err != nil {
		return errors.BadRequest.WithFormat("encode record: %w", err)
	}
	if !bytes.Equal(canonical, dh.Data[0]) {
		return errors.BadRequest.With("record is not in the canonical encoding")
	}
	return nil
}

// hasEpilogue reports whether JSON decoded into v carries "$epilogue", the
// unknown trailing bytes of a value, at any depth.
func hasEpilogue(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v["$epilogue"]; ok {
			return true
		}
		for _, v := range v {
			if hasEpilogue(v) {
				return true
			}
		}
	case []any:
		for _, v := range v {
			if hasEpilogue(v) {
				return true
			}
		}
	}
	return false
}
