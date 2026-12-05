// Copyright 2026 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package execute

import (
	"reflect"

	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
	"gitlab.com/accumulatenetwork/accumulate/pkg/types/messaging"
	"gitlab.com/accumulatenetwork/accumulate/protocol"
)

// CheckEnvelopeSignatureTypes returns an error if the executor version is
// before V2Starbase and the envelope holds an MLDSA87 signature anywhere. The
// error rejects the envelope as a whole, before any of its messages is
// validated or executed, which is the outcome of an envelope that fails to
// decode. Both executor generations call it first in Validate and in
// Block.Process.
func CheckEnvelopeSignatureTypes(version protocol.ExecutorVersion, envelope *messaging.Envelope) error {
	if version.V2StarbaseEnabled() {
		return nil
	}
	if EnvelopeHasSignatureType(envelope, protocol.SignatureTypeMLDSA87) {
		return errors.BadRequest.WithFormat("unsupported signature type %v", protocol.SignatureTypeMLDSA87)
	}
	return nil
}

// EnvelopeHasSignatureType returns true if any value reachable from the
// envelope is a signature of the given type. It walks every exported field,
// pointer, slice, array, map and interface value, so it reaches signatures in
// the envelope's signatures, in messages, in transactions and transaction
// bodies, and in anything those hold, at any depth.
func EnvelopeHasSignatureType(envelope *messaging.Envelope, typ protocol.SignatureType) bool {
	if envelope == nil {
		return false
	}
	w := &sigTypeWalker{typ: typ, seen: map[sigTypeVisit]bool{}}
	return w.walk(reflect.ValueOf(envelope))
}

type sigTypeVisit struct {
	typ reflect.Type
	ptr uintptr
}

type sigTypeWalker struct {
	typ  protocol.SignatureType
	seen map[sigTypeVisit]bool
}

var signatureInterface = reflect.TypeOf((*protocol.Signature)(nil)).Elem()

func (w *sigTypeWalker) isMatch(v reflect.Value) bool {
	if !v.Type().Implements(signatureInterface) || !v.CanInterface() {
		return false
	}
	sig, ok := v.Interface().(protocol.Signature)
	return ok && sig.Type() == w.typ
}

// holdsNothing returns true for types that cannot hold a signature: scalars
// and strings, and arrays and slices of them.
func holdsNothing(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Array, reflect.Slice:
		return holdsNothing(t.Elem())
	case reflect.Interface, reflect.Pointer, reflect.Struct, reflect.Map:
		return false
	default:
		return true
	}
}

// walk visits v and everything it holds. It expects a decoded envelope, which
// is a tree; pointer cycles are tolerated, but a map or slice that contains
// itself is not supported.
func (w *sigTypeWalker) walk(v reflect.Value) bool {
	if !v.IsValid() || holdsNothing(v.Type()) {
		return false
	}

	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return false
		}
		return w.walk(v.Elem())

	case reflect.Pointer:
		if v.IsNil() {
			return false
		}
		key := sigTypeVisit{v.Type(), v.Pointer()}
		if w.seen[key] {
			return false
		}
		w.seen[key] = true
		if w.isMatch(v) {
			return true
		}
		return w.walk(v.Elem())

	case reflect.Struct:
		if v.CanAddr() && w.isMatch(v.Addr()) {
			return true
		}
		if w.isMatch(v) {
			return true
		}
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			if !t.Field(i).IsExported() {
				continue
			}
			if w.walk(v.Field(i)) {
				return true
			}
		}
		return false

	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if w.walk(v.Index(i)) {
				return true
			}
		}
		return false

	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if w.walk(it.Key()) || w.walk(it.Value()) {
				return true
			}
		}
		return false
	}
	return false
}
