package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"sluice/internal/capacity"
	"sluice/internal/configured"
	"sluice/internal/credentials"
)

func TestUpstreamCapacityActualKeyAndWaitSnapshot(t *testing.T) {
	in := hotInput()
	in.UpstreamAccountExclusive = true
	in.Providers[0].Capacity = capacity.Limits{Concurrency: 2}
	in.Providers[1].BaseURL = in.Providers[0].BaseURL
	st, _ := hotStore(t)
	runtime := NewRuntime(capacityView(t, in, strings.Repeat("f", 64)))
	router := hotNew(t, runtime, st)
	route, err := router.graph().Route("deepseek", "a")
	if err != nil {
		t.Fatal(err)
	}
	selection := capacitySelection("one", route)
	first, err := router.AcquireCapacity(selection, route, "actual-env-key")
	if err != nil {
		t.Fatal(err)
	}
	second, err := router.AcquireCapacity(capacitySelection("two", route), route, "actual-env-key")
	if err != nil {
		t.Fatal(err)
	}
	var full *capacity.Full
	if _, err := router.AcquireCapacity(selection, route, "rotated-key"); !errors.As(err, &full) {
		t.Fatal("rotation overlapped actual key")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target := configured.Upstream{Provider: "a", Model: route.ModelID}
	resolved := map[configured.Upstream]capacity.Want{target: {CredentialDigest: credentials.CredentialDigest("actual-env-key"), Origin: configured.UpstreamOrigin(route.BaseURL)}}
	done := make(chan *capacity.Ticket, 1)
	go func() {
		_, ticket, _ := router.WaitTargetCapacity(ctx, selection, []configured.Upstream{target}, time.Now().Add(time.Second), resolved)
		done <- ticket
	}()
	first.Finish(capacity.Finish{})
	select {
	case ticket := <-done:
		if ticket == nil {
			t.Fatal("no actual-key grant")
		}
		ticket.Finish(capacity.Finish{})
	case <-ctx.Done():
		t.Fatal("waited for all same-key traffic to drain")
	}
	second.Finish(capacity.Finish{})
}
