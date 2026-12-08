// Copyright 2025 The Accumulate Authors
//
// Use of this source code is governed by an MIT-style
// license that can be found in the LICENSE file or at
// https://opensource.org/licenses/MIT.

package values

import (
	"gitlab.com/accumulatenetwork/accumulate/pkg/database"
	"gitlab.com/accumulatenetwork/accumulate/pkg/errors"
)

// Value records a value.
type Value[T any] interface {
	database.Record
	Get() (T, error)
	GetAs(any) error
	Put(T) error
}

// List records an unordered list of values as a single record.
type List[T any] interface {
	Value[[]T]
	Add(...T) error
}

// Set records an ordered list of values as a single record.
type Set[T any] interface {
	List[T]
	Remove(T) error
	Index(T) (int, error)
	Find(T) (T, error)
}

// Counted records an insertion-ordered list of values as separate records plus
// a record for the count.
type Counted[T any] interface {
	database.Record
	Get(int) (T, error)
	Put(T) error
	Count() (int, error)
	GetAll() ([]T, error)
	Last() (int, T, error)
	Overwrite([]T) error
}

// Exists reports whether v.Get would return a value rather than a not-found
// error, and leaves v in the state v.Get would leave it in. For a value of a
// nested batch whose parent batches lack it, it does not build the not-found
// error. Any error it returns is the one v.Get returned and is never a
// not-found error. A value that allows missing (Get returns an empty value
// instead of not-found) always exists, so Exists is not a presence check for
// such values.
func Exists[T any](v Value[T]) (bool, error) {
	if u, ok := v.(*value[T]); ok {
		return u.exists()
	}

	_, err := v.Get()
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errors.NotFound):
		return false, nil
	default:
		return false, err
	}
}

// NewValue returns a new value using the given encodable value.
func NewValue[T any](_ any, store database.Store, key *database.Key, allowMissing bool, ev encodableValue[T]) Value[T] {
	return newValue(store, key, allowMissing, ev)
}

// NewList returns a new list using the given encoder and comparison.
func NewList[T any](_ any, store database.Store, key *database.Key, encoder encodableValue[T]) List[T] {
	return newList(store, key, encoder)
}

// NewSet returns a new set using the given encoder and comparison.
func NewSet[T any](_ any, store database.Store, key *database.Key, encoder encodableValue[T], cmp func(u, v T) int) Set[T] {
	return newSet(store, key, encoder, cmp)
}

// NewCounted returns a new counted using the given encodable value type.
func NewCounted[T any](_ any, store database.Store, key *database.Key, new func() encodableValue[T]) Counted[T] {
	return newCounted(store, key, new)
}
