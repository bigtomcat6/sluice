//go:build routertest

package session

import "sluice/internal/configured"

// PublishForTest installs a replacement view through the real publication lock
// discipline so an ordinary test can prove the single-publication barrier with
// actual consumers. It exists only under the routertest build tag (test_build
// identity); the production package exposes no publish or hot-load API.
func (r *Runtime) PublishForTest(view *configured.View) {
	r.MutationMu.Lock()
	defer r.MutationMu.Unlock()
	r.publishCandidate(view)
}
