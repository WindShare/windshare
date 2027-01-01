package spake2

import (
	"fmt"
	"io"
	"sync/atomic"
)

// Copies must share a single consumption decision. Otherwise a late callback
// could accept or derive a key from a buffer another callback already erased.
type singleUse[T any] struct{ slot *atomic.Pointer[T] }

func protect[T any](value T) singleUse[T] {
	slot := new(atomic.Pointer[T])
	slot.Store(&value)
	return singleUse[T]{slot}
}

func (s singleUse[T]) take() (value T) {
	if s.slot == nil {
		return value
	}
	if stored := s.slot.Swap(nil); stored != nil {
		return *stored
	}
	return value
}

// Unexported fields prevent JSON serialization but fmt still traverses them.
func (singleUse[T]) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[spake2]") }
