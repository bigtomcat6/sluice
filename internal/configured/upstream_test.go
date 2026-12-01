package configured

import "testing"

func TestUpstreamOriginAndRevision(t *testing.T) {
	for base, want := range map[string]string{
		"https://EXAMPLE.invalid:443/v1": "https://example.invalid",
		"http://example.invalid:80/a/b":  "http://example.invalid",
		"http://example.invalid:8080/a":  "http://example.invalid:8080",
		"https://[2001:db8::1]:8443/v1":  "https://[2001:db8::1]:8443",
	} {
		if got := UpstreamOrigin(base); got != want {
			t.Fatalf("origin %s = %s", base, got)
		}
	}
	in := routingFixture()
	off := mustGraph(t, in)
	in.UpstreamAccountExclusive = true
	on := mustGraph(t, in)
	if off.UpstreamAccountExclusive() || !on.UpstreamAccountExclusive() || off.PublicRevision() == on.PublicRevision() || off.PrivateRevision() == on.PrivateRevision() {
		t.Fatal("switch not revision-authoritative")
	}
	projection := off.UpstreamConfig()
	if len(projection.ProviderUpstreams) != len(in.Providers) {
		t.Fatal("disabled traffic not projected")
	}
	projection.ProviderUpstreams["a"] = "mutated"
	if off.UpstreamConfig().ProviderUpstreams["a"] == "mutated" {
		t.Fatal("projection aliases graph")
	}
}
