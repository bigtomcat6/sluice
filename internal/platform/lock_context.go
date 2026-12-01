package platform

import (
	"context"
	"time"
)

// WaitLock makes an existing mutex's TryLock or TryRLock deadline-aware without
// leaving a goroutine blocked on the mutex after the caller returns.
func WaitLock(ctx context.Context, tryLock func() bool) bool {
	if ctx.Err() != nil {
		return false
	}
	if tryLock() {
		return true
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if ctx.Err() == nil && tryLock() {
				return true
			}
		}
	}
}
