package policy

import (
	"net"
	"reflect"
	"testing"
)

func TestNormalizeFetchEntry(t *testing.T) {
	ok := map[string]string{
		"Example.org":      "example.org:443",
		"example.org.":     "example.org:443",
		"docs.example.org": "docs.example.org:443",
		"example.org:8443": "example.org:8443",
		"127.0.0.1:9000":   "127.0.0.1:9000",
		"[::1]:9000":       "[::1]:9000",
		"[::1]":            "[::1]:443",
		"localhost":        "localhost:443",
	}
	for in, want := range ok {
		got, err := NormalizeFetchEntry(in)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", " ", "*.example.org", "https://example.org", "example.org/x", "u@example.org", "example.org:0", "example.org:99999", "example.org:x", "exa mple.org", "..example.org", "[example.org]", "a..b"} {
		if _, err := NormalizeFetchEntry(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestEffectiveFetchDomainsLayers(t *testing.T) {
	task := []string{"a.example", "b.example", "c.example:8443"}
	t.Setenv("LOOM_GLOBAL_FETCH_DOMAINS", "")
	t.Setenv("LOOM_AGENT_FETCH_DOMAINS", "")
	want := []string{"a.example:443", "b.example:443", "c.example:8443"}
	if got := EffectiveFetchDomains(task); !reflect.DeepEqual(got, want) {
		t.Errorf("no layers: %v", got)
	}
	t.Setenv("LOOM_GLOBAL_FETCH_DOMAINS", "a.example, c.example:8443, x.example")
	if got := EffectiveFetchDomains(task); !reflect.DeepEqual(got, []string{"a.example:443", "c.example:8443"}) {
		t.Errorf("global layer: %v", got)
	}
	t.Setenv("LOOM_AGENT_FETCH_DOMAINS", "c.example:8443")
	if got := EffectiveFetchDomains(task); !reflect.DeepEqual(got, []string{"c.example:8443"}) {
		t.Errorf("agent layer: %v", got)
	}
	// A layer never widens the task list.
	t.Setenv("LOOM_GLOBAL_FETCH_DOMAINS", "zzz.example")
	if got := EffectiveFetchDomains([]string{"a.example"}); len(got) != 0 {
		t.Errorf("disjoint layer must leave nothing, got %v", got)
	}
}

func TestFetchPrivateIP(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "::1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "fe80::1",
		"fd00::1", "100.64.0.1", "0.0.0.0", "::", "224.0.0.1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "2002:7f00:0001::1", "64:ff9b::7f00:1", "240.0.0.1"} {
		if !FetchPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s should be private/reserved", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700:4700::1111", "::ffff:8.8.8.8"} {
		if FetchPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s should be public", s)
		}
	}
}

// Teredo (2001::/32) and IPv4-compatible (::a.b.c.d) addresses are refused outright, even when the
// embedded IPv4 address is public; IPv4-mapped is judged as the IPv4 address.
func TestFetchPrivateIPTeredoAndCompat(t *testing.T) {
	for _, s := range []string{"2001:0:4136:e378:8000:63bf:3fff:fdd2", "2001::1", "::8.8.8.8", "::127.0.0.1", "::10.0.0.1", "::ffff:192.168.0.1"} {
		if !FetchPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s should be refused", s)
		}
	}
	for _, s := range []string{"2001:4860:4860::8888", "2001:1::1"} {
		if FetchPrivateIP(net.ParseIP(s)) {
			t.Errorf("%s is public and outside Teredo", s)
		}
	}
}

func TestFetchHostNamedPrivate(t *testing.T) {
	for host, want := range map[string]bool{"127.0.0.1": true, "::1": true, "10.0.0.5": true, "localhost": true, "example.org": false, "intranet.local": false} {
		if FetchHostNamedPrivate(host) != want {
			t.Errorf("%s: want %v", host, want)
		}
	}
}
