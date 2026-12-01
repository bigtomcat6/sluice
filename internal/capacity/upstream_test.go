package capacity

import (
	"context"
	"errors"
	"testing"
	"time"
)

func exclusiveProjection(on bool) UpstreamConfig {
	return UpstreamConfig{AccountExclusive: on, ProviderUpstreams: map[string]string{"a": "https://same.invalid", "b": "https://same.invalid", "c": "https://other.invalid"}}
}

func accountWant(provider, key string) Want {
	return Want{Provider: provider, Model: "m", CredentialDigest: key}
}

func accountAcquire(t *testing.T, e *Engine, provider, key string) *Ticket {
	t.Helper()
	ticket, err := e.TryAcquire(Holder{Session: provider + key}, accountWant(provider, key))
	if err != nil || ticket == nil {
		t.Fatalf("acquire %s: %v", provider, err)
	}
	return ticket
}

func accountFull(t *testing.T, e *Engine, provider, key string) {
	t.Helper()
	ticket, err := e.TryAcquire(Holder{}, accountWant(provider, key))
	var full *Full
	if !errors.As(err, &full) || ticket != nil {
		t.Fatalf("expected full for %s: %v", provider, err)
	}
}

func TestAccountExclusiveRealIdentityAndLedger(t *testing.T) {
	e := New(Clock{})
	e.Publish(nil, exclusiveProjection(true))
	accountFull(t, e, "a", "") // Unknown must not take even an empty origin.
	a1 := accountAcquire(t, e, "a", "key-one")
	a2 := accountAcquire(t, e, "a", "key-one")
	accountFull(t, e, "a", "rotated")
	accountFull(t, e, "b", "key-one") // Provider is part of account identity.
	c := accountAcquire(t, e, "c", "other")
	c.Finish(Finish{})
	load := e.Inspect(Holder{}, []Want{accountWant("a", "key-one")}).Entries[0]
	if load.Provider.Pending != 2 || load.Provider.Inflight != 0 {
		t.Fatalf("pending ledger: %+v", load.Provider)
	}
	if !a1.AuthorizeSend("a", "m", "https://same.invalid", "key-one") {
		t.Fatal("send refused")
	}
	a1.Dispatched()
	load = e.Inspect(Holder{}, []Want{accountWant("a", "key-one")}).Entries[0]
	if load.Provider.Pending != 1 || load.Provider.Inflight != 1 {
		t.Fatalf("dispatch ledger: %+v", load.Provider)
	}
	a1.Finish(Finish{Hold: &Hold{ExpiresAt: time.Now().Add(time.Minute)}})
	accountFull(t, e, "b", "two")
	a2.Finish(Finish{})
	a2.Finish(Finish{})
	b := accountAcquire(t, e, "b", "two")
	b.Finish(Finish{})
	if len(e.groups) != 0 || len(e.ledger) != 0 {
		t.Fatalf("leaked group/ledger: %d/%d", len(e.groups), len(e.ledger))
	}
}

func TestAccountExclusiveEnableUsesPresentNotHistoricalIdentities(t *testing.T) {
	e := New(Clock{})
	e.Publish(nil, exclusiveProjection(false))
	a := accountAcquire(t, e, "a", "one")
	b := accountAcquire(t, e, "b", "two")
	b.Finish(Finish{})
	e.Publish(nil, exclusiveProjection(true))
	a2 := accountAcquire(t, e, "a", "one")
	a.Finish(Finish{})
	a2.Finish(Finish{})
	// A genuine multi-identity enable latches until the entire origin empties.
	e.Publish(nil, exclusiveProjection(false))
	a = accountAcquire(t, e, "a", "one")
	b = accountAcquire(t, e, "b", "two")
	e.Publish(nil, exclusiveProjection(true))
	if a.AuthorizeSend("a", "m", "https://same.invalid", "one") {
		t.Fatal("pending send bypassed drain")
	}
	b.Finish(Finish{})
	accountFull(t, e, "a", "one")
	e.Publish(nil, exclusiveProjection(false))
	a2 = accountAcquire(t, e, "a", "one")
	if !a2.AuthorizeSend("a", "m", "https://same.invalid", "one") {
		t.Fatal("disabled latch blocked send")
	}
	e.Publish(nil, exclusiveProjection(true))
	accountFull(t, e, "a", "one")
	a.Finish(Finish{})
	accountFull(t, e, "a", "one")
	a2.Finish(Finish{})
	next := accountAcquire(t, e, "a", "one")
	next.Finish(Finish{})
}

func TestAccountExclusiveFrozenOriginAndSendIdentity(t *testing.T) {
	e := New(Clock{})
	e.Publish(nil, exclusiveProjection(true))
	a := accountAcquire(t, e, "a", "one")
	if a.AuthorizeSend("a", "m", "https://same.invalid", "two") {
		t.Fatal("lease changed key")
	}
	projection := exclusiveProjection(true)
	projection.ProviderUpstreams["a"] = "https://moved.invalid"
	e.Publish(nil, projection)
	if a.AuthorizeSend("a", "m", "https://same.invalid", "one") || e.ActiveProvider("b") != "" {
		t.Fatal("moved provider reused old identity")
	}
	accountFull(t, e, "b", "two")
	a2 := accountAcquire(t, e, "a", "two")
	a.Finish(Finish{})
	b := accountAcquire(t, e, "b", "two")
	b.Finish(Finish{})
	a2.Finish(Finish{})
}

func TestAccountExclusiveSelectKeepsOriginSlots(t *testing.T) {
	e := New(Clock{})
	e.Publish(nil, exclusiveProjection(true))
	a := accountAcquire(t, e, "a", "one")
	defer a.Finish(Finish{})
	leaf := func(provider, key string) SelectNode {
		want := accountWant(provider, key)
		return SelectNode{Key: provider, Kind: "leaf", Want: &want}
	}
	root := SelectNode{Key: "pool", Kind: "sequential", Children: []SelectNode{leaf("b", "two"), leaf("c", "three"), leaf("a", "one")}}
	pick, ticket, err := e.SelectAcquire(Holder{}, root)
	if err != nil || pick.Want.Provider != "a" {
		t.Fatalf("active same-origin slot not promoted: %+v %v", pick, err)
	}
	ticket.Finish(Finish{})
	root.Children = root.Children[:2] // Frozen candidates do not include A.
	pick, ticket, err = e.SelectAcquire(Holder{}, root)
	if err != nil || pick.Want.Provider != "c" {
		t.Fatalf("expanded frozen candidates: %+v %v", pick, err)
	}
	ticket.Finish(Finish{})
	// A provider moved into A's current origin cannot donate its old frozen
	// origin slot to A across the unrelated C candidate.
	b := leaf("b", "two")
	b.Want.Origin = "https://old-b.invalid"
	root.Children = []SelectNode{b, leaf("c", "three"), leaf("a", "one")}
	pick, ticket, err = e.SelectAcquire(Holder{}, root)
	if err != nil || pick.Want.Provider != "c" {
		t.Fatalf("cross-frozen-origin promotion: %+v %v", pick, err)
	}
	ticket.Finish(Finish{})
}

func TestAccountExclusiveWaitUsesActualDigestBeforeOriginEmpty(t *testing.T) {
	e := New(Clock{})
	e.Publish(Config{{Provider: "a"}: {Concurrency: 2}}, exclusiveProjection(true))
	a1 := accountAcquire(t, e, "a", "env-snapshot")
	a2 := accountAcquire(t, e, "a", "env-snapshot")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan *Ticket, 1)
	go func() {
		_, ticket, _ := e.Wait(ctx, WaitSpec{Wants: []Want{accountWant("a", "env-snapshot")}, Hot: -1}, time.Now().Add(time.Second))
		done <- ticket
	}()
	a1.Finish(Finish{})
	select {
	case ticket := <-done:
		if ticket == nil {
			t.Fatal("wait never reused active account")
		}
		ticket.Finish(Finish{})
	case <-ctx.Done():
		t.Fatal("wait required complete origin drain")
	}
	a2.Finish(Finish{})
}

func TestAccountExclusiveHoldIsNotCommunication(t *testing.T) {
	e := New(Clock{})
	e.Publish(Config{{Provider: "a"}: {Concurrency: 1}}, exclusiveProjection(true))
	a := accountAcquire(t, e, "a", "one")
	a.Dispatched()
	a.Finish(Finish{Hold: &Hold{StrongUntil: time.Now().Add(time.Minute), ExpiresAt: time.Now().Add(time.Hour)}})
	if len(e.holds) != 1 {
		t.Fatal("fixture did not leave a real strong hold")
	}
	b := accountAcquire(t, e, "b", "two")
	b.Finish(Finish{})
}
