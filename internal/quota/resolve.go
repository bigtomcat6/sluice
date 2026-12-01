package quota

import (
	"context"

	"sluice/internal/credentials"
)

// ResolveCredential bounds quota callers even if a local file system stalls.
// A timed-out file read retains its permit until it exits; later polls wait
// for capacity with their own context instead of starting more blocked reads.
func (s *Service) ResolveCredential(ctx context.Context, ref credentials.Ref) (string, error) {
	switch ref.Kind {
	case credentials.KindFile, credentials.KindManagedLocal, credentials.KindOpenCode:
		return s.resolveFileCredential(ctx, func() (string, error) { return credentials.Resolve(ctx, ref) })
	default:
		return credentials.Resolve(ctx, ref)
	}
}

func (s *Service) resolveFileCredential(ctx context.Context, read func() (string, error)) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case s.credentialSlots <- struct{}{}:
	}
	if err := ctx.Err(); err != nil {
		<-s.credentialSlots
		return "", err
	}
	type result struct {
		key string
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-s.credentialSlots }()
		key, err := read()
		done <- result{key, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-done:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return r.key, r.err
	}
}
