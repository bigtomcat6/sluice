package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
	"sluice/internal/session"
)

var errCapacitySnapshotChanged = errors.New("capacity credential snapshot changed")

// Resolve only exposed frozen leaves, before taking the engine mutex. A failed
// credential removes only that candidate, never widens a bound/first node.
func (d *Dispatcher) prepareAllocationCapacity(ctx context.Context, endpoint string, root capacity.SelectNode) (capacity.SelectNode, error) {
	type prepared struct {
		want capacity.Want
		err  error
	}
	snapshots := map[configured.Upstream]prepared{}
	var walk func(capacity.SelectNode) (capacity.SelectNode, error)
	walk = func(node capacity.SelectNode) (capacity.SelectNode, error) {
		if node.Want != nil {
			target := configured.Upstream{Provider: node.Want.Provider, Model: node.Want.Model}
			p, ok := snapshots[target]
			if !ok {
				p.want, p.err = d.router.PrepareCapacityWant(ctx, endpoint, *node.Want)
				snapshots[target] = p
			}
			if p.err != nil {
				return capacity.SelectNode{}, p.err
			}
			want := p.want
			want.Tokens = node.Want.Tokens
			node.Want = &want
			return node, nil
		}
		children := make([]capacity.SelectNode, 0, len(node.Children))
		var firstErr error
		for i, child := range node.Children {
			// first exposes only its head, not a fallback list.
			if node.Kind == "first" && i > 0 {
				break
			}
			next, err := walk(child)
			if err != nil {
				var se *session.Error
				if !errors.As(err, &se) || se.Code != session.CodeCredentialUnavailable || node.Kind == "first" || node.Kind == "bound" {
					return capacity.SelectNode{}, err
				}
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			children = append(children, next)
		}
		if len(children) == 0 && firstErr != nil {
			return capacity.SelectNode{}, firstErr
		}
		node.Children = children
		return node, nil
	}
	return walk(root)
}

// authorizeCapacitySend refunds a revoked reservation before waiting for the
// exact immutable send snapshot. In particular it never waits with its own
// ticket occupying a draining origin. No fallback or attempt number is added.
func (d *Dispatcher) authorizeCapacitySend(ctx context.Context, sel *session.RequestSelection, route configured.Route, key, sendURL string, ticket **capacity.Ticket, deadline *time.Time, attempt int64) error {
	return d.capacitySnapshot(ctx, sel, route, key, sendURL, ticket, deadline, attempt, true)
}

func (d *Dispatcher) capacitySnapshot(ctx context.Context, sel *session.RequestSelection, route configured.Route, key, sendURL string, ticket **capacity.Ticket, deadline *time.Time, attempt int64, send bool) error {
	engine := d.runtime.Capacity()
	if engine == nil {
		return nil
	}
	origin, digest := configured.UpstreamOrigin(route.BaseURL), credentials.CredentialDigest(key)
	if origin != configured.UpstreamOrigin(sendURL) {
		return &Error{Code: "config_changed", Status: http.StatusServiceUnavailable}
	}
	want := capacity.Want{Provider: route.ProviderID, Model: route.ModelID, Tokens: sel.EstimatedTokens(), CredentialDigest: digest, Origin: origin}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.isDraining() {
			return errCapacityDraining
		}
		isCurrent, allowed := d.router.AuthorizeCapacitySnapshot(sel, route, key, *ticket, send)
		if !isCurrent {
			return allocationConfigChangedError()
		}
		if allowed {
			return nil
		}
		finishCapacity(*ticket, capacity.Finish{})
		*ticket = nil
		if deadline.IsZero() {
			*deadline = d.now().Add(d.waitBudget())
		}
		next, err := engine.TryAcquire(sel.CapacityHolder(), want)
		if err == nil {
			*ticket = next
			continue
		}
		var full *capacity.Full
		if !errors.As(err, &full) {
			return err
		}
		if !deadline.After(d.now()) {
			return full
		}
		waitCtx, cancel := withDrain(ctx, d.drainWake)
		if facts := sel.AllocationFacts(); facts != nil {
			leaf := capacity.SelectNode{Key: route.ProviderID, Kind: "leaf", Want: &want}
			_, next, err = d.runAllocationCapacityWait(waitCtx, capacity.SelectWaitSpec{Holder: sel.CapacityHolder(), Root: leaf}, *deadline, attempt, facts, d.allocationWaitGuard(nil, sel))
		} else {
			target := configured.Upstream{Provider: route.ProviderID, Model: route.ModelID}
			var disposition waitDisposition
			_, next, disposition, err = d.awaitCapacity(waitCtx, sel, []configured.Upstream{target}, *deadline, capacity.ShrinkWatch{}, map[configured.Upstream]capacity.Want{target: want})
			if disposition == waitRestart {
				err = capacity.ErrRepublished
			}
			if disposition == waitExpired {
				err = capacity.ErrWaitExpired
			}
		}
		cause := context.Cause(waitCtx)
		cancel()
		if err == nil {
			*ticket = next
			continue
		}
		if errors.Is(cause, errCapacityDraining) {
			return errCapacityDraining
		}
		if errors.Is(err, capacity.ErrRepublished) {
			continue
		}
		if errors.Is(err, capacity.ErrWaitExpired) {
			return full
		}
		return err
	}
}
