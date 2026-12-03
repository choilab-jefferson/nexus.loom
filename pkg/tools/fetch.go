package tools

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

const (
	maxFetchRedirects = 5
	fetchTimeout      = 30 * time.Second
	fetchMarkerRoom   = 64 // bytes of the output budget reserved for the truncation marker
	fetchMinBody      = 128
)

// fetcher performs fetch_url requests. lookup and tlsConfig are injectable so tests can use a
// fake resolver and TLS test servers; the zero values mean the system resolver and system roots.
type fetcher struct {
	lookup    func(ctx context.Context, host string) ([]net.IP, error)
	tlsConfig *tls.Config
}

var defaultFetcher = &fetcher{}

func (f *fetcher) resolve(ctx context.Context, host string) ([]net.IP, error) {
	if f.lookup != nil {
		return f.lookup(ctx, host)
	}
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

func fetchDeny(format string, a ...any) error {
	return &policy.ViolationError{Reason: "fetch_url: " + fmt.Sprintf(format, a...), Kind: policy.KindAllowlist}
}

// FetchHost returns the host of a fetch_url call's url argument, the only part of it that is
// traced (never the path or query, which can carry secrets). "" when absent or unparsable.
func FetchHost(args map[string]any) string {
	u, err := url.Parse(strings.TrimSpace(getString(args, "url")))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// checkFetchTarget enforces https, no userinfo and the user-named host:port allowlist.
// It runs on the first request and again on every redirect hop.
func checkFetchTarget(u *url.URL, cfg *policy.PolicyConfig) error {
	if u.Scheme != "https" {
		return fetchDeny("https only (got scheme %q)", u.Scheme)
	}
	if u.User != nil {
		return fetchDeny("credentials in the URL are refused")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return fetchDeny("URL has no host")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if !policy.FetchAllowed(cfg, net.JoinHostPort(host, port)) {
		return fetchDeny("host %q is not in the allowed fetch domains (--allow-fetch)", net.JoinHostPort(host, port))
	}
	return nil
}

// dial resolves the host, refuses private targets unless the user named one, and connects to
// the vetted address itself so a second DNS answer cannot redirect the connection.
func (f *fetcher) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else if ips, err = f.resolve(ctx, host); err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no address for %q", host)
	}
	named := policy.FetchHostNamedPrivate(host)
	for _, ip := range ips {
		switch {
		case host == "localhost" && !ip.IsLoopback():
			return nil, fetchDeny("name localhost resolved to non-loopback address %s", ip)
		case !named && policy.FetchPrivateIP(ip):
			return nil, fetchDeny("host %q resolves to a private, loopback or link-local address; only an IP literal or localhost named in --allow-fetch may reach one", host)
		}
	}
	var lastErr error
	d := net.Dialer{}
	for _, ip := range ips {
		c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (f *fetcher) client(cfg *policy.PolicyConfig) *http.Client {
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if f.tlsConfig != nil {
		tc = f.tlsConfig.Clone()
	}
	return &http.Client{
		Timeout: fetchTimeout,
		// No Jar: no cookies are stored or sent. No headers beyond the fixed ones below are set.
		Transport: &http.Transport{
			Proxy:                 nil, // an environment proxy would bypass the address checks
			DialContext:           f.dial,
			TLSClientConfig:       tc,
			DisableCompression:    true,
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: fetchTimeout,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxFetchRedirects {
				return fmt.Errorf("stopped after %d redirects", maxFetchRedirects)
			}
			req.Header.Del("Referer") // the previous URL (path, query) is not forwarded
			return checkFetchTarget(req.URL, cfg)
		},
	}
}

func textMediaType(ct string) (known, text bool) {
	if strings.TrimSpace(ct) == "" {
		return false, false
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return true, false
	}
	switch {
	case strings.HasPrefix(mt, "text/"), strings.HasSuffix(mt, "+json"), strings.HasSuffix(mt, "+xml"):
		return true, true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript", "application/x-yaml", "application/yaml":
		return true, true
	}
	return true, false
}

// execFetchURL implements fetch_url: one https GET to a user-named host, response text only.
func execFetchURL(ctx context.Context, args map[string]any, cfg *policy.PolicyConfig) (string, error) {
	return defaultFetcher.fetch(ctx, args, cfg)
}

func (f *fetcher) fetch(ctx context.Context, args map[string]any, cfg *policy.PolicyConfig) (string, error) {
	if cfg.PHIMode {
		return "", fetchDeny("refused under --phi")
	}
	if len(cfg.FetchDomains) == 0 {
		return "", fetchDeny("not enabled (--allow-fetch DOMAIN)")
	}
	raw := strings.TrimSpace(getString(args, "url"))
	if raw == "" {
		return "", &policy.ViolationError{Reason: "fetch_url: url is required", Kind: policy.KindMalformed}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", &policy.ViolationError{Reason: "fetch_url: invalid url", Kind: policy.KindMalformed}
	}
	u.Fragment = ""
	if err := checkFetchTarget(u, cfg); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "loom-fetch")
	req.Header.Set("Accept", "text/*, application/json;q=0.9, application/xml;q=0.8")
	resp, err := f.client(cfg).Do(req)
	if err != nil {
		var v *policy.ViolationError
		if errors.As(err, &v) {
			return "", v
		}
		return "", fmt.Errorf("fetch_url: request failed: %s", errSummary(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("fetch_url: HTTP status %d", resp.StatusCode)
	}
	if known, text := textMediaType(resp.Header.Get("Content-Type")); known && !text {
		return "", fmt.Errorf("fetch_url: non-text content type %q refused", resp.Header.Get("Content-Type"))
	}
	limit := cfg.MaxOutputBytes
	if limit <= 0 {
		limit = policy.DefaultToolResultBytes
	}
	if limit -= fetchMarkerRoom; limit < fetchMinBody {
		limit = fetchMinBody
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return "", fmt.Errorf("fetch_url: read failed: %s", errSummary(err))
	}
	truncated := len(body) > limit
	if truncated {
		body = body[:limit]
		for i := 0; i < utf8.UTFMax-1 && !utf8.Valid(body); i++ {
			body = body[:len(body)-1] // the cut may sit inside a multi-byte rune
		}
	}
	if bytes.IndexByte(body, 0) >= 0 || !utf8.Valid(body) {
		return "", fmt.Errorf("fetch_url: response is not text (binary content refused)")
	}
	out := string(body)
	if truncated {
		out += fmt.Sprintf("\n[loom: response truncated at %d bytes]", len(body))
	}
	return out, nil
}

// errSummary reports a transport error without the request URL (url.Error embeds it, and the
// URL path and query are not traced or echoed).
func errSummary(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err.Error()
}
