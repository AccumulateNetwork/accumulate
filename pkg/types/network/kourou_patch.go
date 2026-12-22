// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package network

import (
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// KourouPatch1 turns on the executor changes made after v2-kourou was
// activated: network updates only from the directory, refused network account
// updates kept out of the pending globals, config entries only in canonical
// form, block anchors bound to their source and ordered by height and
// authorized by signatures alone, and the executor version recorded in root
// index entries and anchors.
const KourouPatch1 = 1

// KourouPatchEnabled reports whether the given level of the changes made after
// v2-kourou is on. Before v2-kourou none is. Under v2-kourou a level is on once
// the network's globals turn it on, so blocks executed before that replay as
// they did. Every later executor version includes every level.
func (g *GlobalValues) KourouPatchEnabled(level uint64) bool {
	switch {
	case g.ExecutorVersion > protocol.ExecutorVersionV2Kourou:
		return true
	case g.ExecutorVersion < protocol.ExecutorVersionV2Kourou:
		return false
	}
	return g.Globals != nil && g.Globals.KourouPatch >= level
}

// CheckKourouPatchKept refuses new globals that would lower the KourouPatch
// level of the previous globals. Every globals write replaces the whole value,
// and the level is encoded only when it is not zero, so a write made by tooling
// that predates the field would otherwise turn every level off again.
func CheckKourouPatchKept(prev, next *protocol.NetworkGlobals) error {
	var was, now uint64
	if prev != nil {
		was = prev.KourouPatch
	}
	if next != nil {
		now = next.KourouPatch
	}
	if now < was {
		return errors.BadRequest.WithFormat("globals cannot lower the KourouPatch level: %d < %d", now, was)
	}
	return nil
}
