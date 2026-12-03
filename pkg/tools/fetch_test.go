package tools

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

// fetchTLS returns a fetcher that trusts srv's certificate; lookup may be nil.
func fetchTLS(t *testing.T, srv *httptest.Server, lookup func(context.Context, string) ([]net.IP, error)) *fetcher {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return &fetcher{lookup: lookup, tlsConfig: &tls.Config{RootCAs: pool}}
}

func hostPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func fetchCfg(t *testing.T, entries ...string) *policy.PolicyConfig {
	t.Helper()
	cfg := policy.DefaultPolicyConfig(t.TempDir())
	norm, err := policy.NormalizeFetchEntries(entries)
	if err != nil {
		t.Fatal(err)
	}
	cfg.FetchDomains = norm
	return cfg
}

func wantAllowlist(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want allowlist error containing %q, got nil", substr)
	}
	kind, ok := policy.ViolationKindOf(err)
	if !ok || kind != policy.KindAllowlist {
		t.Fatalf("want allowlist violation, got kind=%v ok=%v err=%v", kind, ok, err)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q lacks %q", err, substr)
	}
}

func fetchArgs(u string) map[string]any { return map[string]any{"url": u} }

func TestFetchAllowedHostReturnsText(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, "hello page")
	}))
	defer srv.Close()
	f := fetchTLS(t, srv, nil)
	out, err := f.fetch(context.Background(), fetchArgs(srv.URL+"/x?q=1#frag"), fetchCfg(t, hostPort(t, srv)))
	if err != nil || out != "hello page" {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestFetchSendsNoCookiesOrAuth(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		if r.URL.Path == "/start" {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secret"})
			http.Redirect(w, r, "/next", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()
	f := fetchTLS(t, srv, nil)
	if _, err := f.fetch(context.Background(), fetchArgs(srv.URL+"/start"), fetchCfg(t, hostPort(t, srv))); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("want 2 requests, got %d", len(seen))
	}
	for i, h := range seen {
		for _, k := range []string{"Cookie", "Authorization", "Proxy-Authorization", "Referer"} {
			if h.Get(k) != "" {
				t.Errorf("request %d sent %s=%q", i, k, h.Get(k))
			}
		}
	}
}

func TestFetchCapsResponse(t *testing.T) {
	body := strings.Repeat("0123456789é", 500) // multi-byte runes: the cut must not split one
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	f := fetchTLS(t, srv, nil)
	cfg := fetchCfg(t, hostPort(t, srv))
	cfg.MaxOutputBytes = 512
	out, err := f.fetch(context.Background(), fetchArgs(srv.URL), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > 512 || !strings.Contains(out, "[loom: response truncated at ") {
		t.Fatalf("len=%d out tail=%q", len(out), out[max(0, len(out)-80):])
	}
	if strings.ContainsRune(out, '�') {
		t.Fatal("cut split a rune")
	}
	// Through Execute the capped text passes the usual clamp untouched.
	old := defaultFetcher
	defaultFetcher = f
	defer func() { defaultFetcher = old }()
	res, err := Execute(context.Background(), "fetch_url", fetchArgs(srv.URL), cfg)
	if err != nil || res.IsError || res.Truncated || res.Output != out {
		t.Fatalf("Execute: %+v, %v", res, err)
	}
}

func TestFetchOtherHostHTTPAndUserinfoRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "x") }))
	defer srv.Close()
	f := fetchTLS(t, srv, nil)
	cfg := fetchCfg(t, hostPort(t, srv))
	cases := map[string]string{
		"https://other.example/":                                "not in the allowed fetch domains",
		"https://127.0.0.1:1/":                                  "not in the allowed fetch domains", // same host, other port
		"http://" + hostPort(t, srv) + "/":                      "https only",
		"ftp://" + hostPort(t, srv) + "/":                       "https only",
		"https://user:pw@" + hostPort(t, srv) + "/":             "credentials",
		"//" + hostPort(t, srv) + "/":                           "https only",
		"https://" + strings.ToUpper("OTHER.example") + "/path": "not in the allowed fetch domains",
	}
	for u, want := range cases {
		_, err := f.fetch(context.Background(), fetchArgs(u), cfg)
		wantAllowlist(t, err, want)
	}
}

func TestFetchRedirects(t *testing.T) {
	var other *httptest.Server
	other = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "other") }))
	defer other.Close()
	var self string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			w.Header().Set("Content-Type", "text/plain")
			fmt.Fprint(w, "final")
		case "/off":
			http.Redirect(w, r, other.URL+"/", http.StatusFound)
		case "/http":
			http.Redirect(w, r, "http://"+self+"/final", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	}))
	defer srv.Close()
	self = hostPort(t, srv)
	f := fetchTLS(t, srv, nil)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	pool.AddCert(other.Certificate())
	f.tlsConfig = &tls.Config{RootCAs: pool}
	cfg := fetchCfg(t, self)

	if out, err := f.fetch(context.Background(), fetchArgs(srv.URL+"/ok"), cfg); err != nil || out != "final" {
		t.Fatalf("on-list redirect: %q, %v", out, err)
	}
	_, err := f.fetch(context.Background(), fetchArgs(srv.URL+"/off"), cfg)
	wantAllowlist(t, err, "not in the allowed fetch domains")
	_, err = f.fetch(context.Background(), fetchArgs(srv.URL+"/http"), cfg)
	wantAllowlist(t, err, "https only")
	if _, err = f.fetch(context.Background(), fetchArgs(srv.URL+"/loop"), cfg); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("loop: %v", err)
	}
}

func TestFetchRefusedUnderPHIAndWhenNotEnabled(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request must not reach the server")
	}))
	defer srv.Close()
	f := fetchTLS(t, srv, nil)
	cfg := fetchCfg(t, hostPort(t, srv))
	cfg.PHIMode = true
	_, err := f.fetch(context.Background(), fetchArgs(srv.URL), cfg)
	wantAllowlist(t, err, "--phi")

	cfg = policy.DefaultPolicyConfig(t.TempDir())
	_, err = f.fetch(context.Background(), fetchArgs(srv.URL), cfg)
	wantAllowlist(t, err, "not enabled")

	// Through Execute both are recoverable observations, not run-ending errors.
	old := defaultFetcher
	defaultFetcher = f
	defer func() { defaultFetcher = old }()
	cfg = fetchCfg(t, hostPort(t, srv))
	cfg.PHIMode = true
	res, err := Execute(context.Background(), "fetch_url", fetchArgs(srv.URL), cfg)
	if err != nil || !res.IsError || res.ViolationKind != "allowlist" {
		t.Fatalf("Execute under phi: %+v, %v", res, err)
	}
}

func TestFetchNamedHostResolvingPrivateIsRefused(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request must not reach the server")
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(hostPort(t, srv))
	for _, ip := range []string{"127.0.0.1", "10.0.0.7", "169.254.169.254", "::1", "192.168.0.1"} {
		lookup := func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP(ip)}, nil
		}
		f := fetchTLS(t, srv, lookup)
		cfg := fetchCfg(t, "docs.example.org:"+port)
		_, err := f.fetch(context.Background(), fetchArgs("https://docs.example.org:"+port+"/"), cfg)
		wantAllowlist(t, err, "private, loopback or link-local")
	}
	// localhost resolving to a non-loopback address is refused too.
	f := fetchTLS(t, srv, func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("10.0.0.7")}, nil })
	_, err := f.fetch(context.Background(), fetchArgs("https://localhost:"+port+"/"), fetchCfg(t, "localhost:"+port))
	wantAllowlist(t, err, "localhost")
}

func TestFetchUserNamedIPLiteralAndLocalhostMayReachLoopback(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(hostPort(t, srv))
	// Certificate is valid for 127.0.0.1 and example.com: IP literal works directly.
	f := fetchTLS(t, srv, nil)
	if out, err := f.fetch(context.Background(), fetchArgs(srv.URL), fetchCfg(t, hostPort(t, srv))); err != nil || out != `{"ok":true}` {
		t.Fatalf("ip literal: %q, %v", out, err)
	}
	// "localhost" named by the user, resolved to loopback (cert does not cover the name, so trust is relaxed here only).
	f = fetchTLS(t, srv, func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("127.0.0.1")}, nil })
	f.tlsConfig.InsecureSkipVerify = true //nolint: test server certificate has no localhost name
	if out, err := f.fetch(context.Background(), fetchArgs("https://localhost:"+port+"/"), fetchCfg(t, "localhost:"+port)); err != nil || out != `{"ok":true}` {
		t.Fatalf("localhost: %q, %v", out, err)
	}
}

func TestFetchRefusesNonTextAndBadStatus(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/img":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "\x89PNG")
		case "/bin":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("ab\x00cd"))
		case "/404":
			http.NotFound(w, r)
		case "/noct":
			w.Header()["Content-Type"] = nil
			fmt.Fprint(w, "plain body")
		}
	}))
	defer srv.Close()
	f := fetchTLS(t, srv, nil)
	cfg := fetchCfg(t, hostPort(t, srv))
	for path, want := range map[string]string{"/img": "non-text content type", "/bin": "binary", "/404": "HTTP status 404"} {
		_, err := f.fetch(context.Background(), fetchArgs(srv.URL+path), cfg)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
		if _, isViolation := policy.ViolationKindOf(err); isViolation {
			t.Errorf("%s: ordinary failure must not be a policy violation", path)
		}
	}
	if out, err := f.fetch(context.Background(), fetchArgs(srv.URL+"/noct"), cfg); err != nil || out != "plain body" {
		t.Errorf("missing content type: %q, %v", out, err)
	}
}

func TestFetchErrorDoesNotEchoURLQuery(t *testing.T) {
	// Connection refused on a closed port, entry allows it.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	_, err = (&fetcher{}).fetch(context.Background(), fetchArgs("https://"+addr+"/p?token=SECRET"), fetchCfg(t, addr))
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error must not echo the query: %v", err)
	}
	var v *policy.ViolationError
	if errors.As(err, &v) {
		t.Fatalf("network failure is not a violation: %v", err)
	}
}

func TestFetchHostTracesHostOnly(t *testing.T) {
	if h := FetchHost(map[string]any{"url": "https://Docs.Example.org:8443/a/b?token=SECRET#x"}); h != "docs.example.org" {
		t.Errorf("host = %q", h)
	}
	if h := FetchHost(map[string]any{"url": "::bad"}); h != "" {
		t.Errorf("bad url host = %q", h)
	}
	if h := FetchHost(map[string]any{}); h != "" {
		t.Errorf("missing url host = %q", h)
	}
}

func TestFetchSchemaPresentAndMalformedURL(t *testing.T) {
	found := false
	for _, s := range BuiltinSchemas() {
		found = found || s.Name == "fetch_url"
	}
	if !found {
		t.Fatal("fetch_url schema missing")
	}
	cfg := fetchCfg(t, "example.org")
	_, err := (&fetcher{}).fetch(context.Background(), fetchArgs(""), cfg)
	if kind, ok := policy.ViolationKindOf(err); !ok || kind != policy.KindMalformed {
		t.Fatalf("empty url: %v", err)
	}
}
