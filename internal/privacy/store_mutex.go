package privacy

import (
	"context"
	"sync"
)

// All store operations use this single ownership primitive. The zero value
// supports existing Lock/Unlock callers; state remains behind TokenStore's
// shared pointer, so copying the public wrapper does not copy lock ownership.
type storeMutex struct {
	once sync.Once
	gate chan struct{}
}

func (m *storeMutex) init() { m.once.Do(func() { m.gate = make(chan struct{}, 1) }) }
func (m *storeMutex) Lock() { m.init(); m.gate <- struct{}{} }
func (m *storeMutex) Unlock() {
	select {
	case <-m.gate:
	default:
		panic("sync: unlock of unlocked mutex")
	}
}
func (m *storeMutex) LockContext(ctx context.Context) error {
	if err := maskingContextError(ctx); err != nil {
		return err
	}
	m.init()
	select {
	case m.gate <- struct{}{}:
		if err := maskingContextError(ctx); err != nil {
			m.Unlock()
			return err
		}
		return nil
	case <-ctx.Done():
		return maskingContextError(ctx)
	}
}
