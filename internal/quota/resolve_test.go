package quota

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestQuotaFileCredentialTimeoutDoesNotAccumulateBlockedReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New()
		release := make(chan struct{})
		var started, finished atomic.Int32
		read := func() (string, error) {
			started.Add(1)
			<-release // Simulate an OS read that cannot be canceled.
			finished.Add(1)
			return "synthetic", nil
		}
		for range 2 * cap(s.credentialSlots) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_, err := s.resolveFileCredential(ctx, read)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("blocked credential read = %v; want deadline", err)
			}
		}
		close(release)
		synctest.Wait()
		if started.Load() != int32(cap(s.credentialSlots)) || finished.Load() != started.Load() {
			t.Fatalf("credential reads started %d, finished %d", started.Load(), finished.Load())
		}
		if _, err := s.resolveFileCredential(context.Background(), read); err != nil {
			t.Fatal("reads did not recover after stalled workers exited")
		}
	})
}
