package checker

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"relay-monitor/internal/provider"
)

const UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// maxUpstreamBodyBytes caps how much of an untrusted relay response the checker
// buffers. Health/capability/balance replies are small; a hostile or broken
// station could otherwise stream an unbounded body into io.ReadAll and OOM the
// monitor. Mirrors the proxy's own response cap.
const maxUpstreamBodyBytes = 8 * 1024 * 1024

// readLimited reads up to maxUpstreamBodyBytes+1 from r and reports whether the
// body exceeded the cap. Callers treat an over-limit body as a failure rather
// than trusting a truncated parse.
func readLimited(r io.Reader) (body []byte, tooLarge bool, err error) {
	body, err = io.ReadAll(io.LimitReader(r, maxUpstreamBodyBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > maxUpstreamBodyBytes {
		return body[:maxUpstreamBodyBytes], true, nil
	}
	return body, false, nil
}

// errBodyTooLarge is returned when an upstream response exceeds the read cap.
var errBodyTooLarge = fmt.Errorf("upstream response body exceeds %d bytes", maxUpstreamBodyBytes)

// NewClient creates an *http.Client optimized for proxy use.
// The client-level timeout is disabled (0) because proxy uses per-request
// context timeouts. A global timeout would kill long-running streaming connections.
func NewClient(caFiles map[string]string, outboundProxyURL string) (*http.Client, error) {
	var outboundProxy *url.URL
	if outboundProxyURL != "" {
		u, err := url.Parse(outboundProxyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("outbound_proxy_url must be an absolute HTTP or HTTPS proxy URL")
		}
		outboundProxy = u
	}
	transport := &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if !provider.UsesOutboundProxy(req.Context()) {
				return nil, nil
			}
			if outboundProxy == nil {
				return nil, fmt.Errorf("outbound proxy is not configured")
			}
			return outboundProxy, nil
		},
		MaxIdleConns: 200,
		// Relay traffic concentrates on a few hosts (the checker fans out 16-wide
		// and the proxy routes to a small provider set), so a per-host idle cap of
		// 10 forced constant TLS re-handshakes. Raise it to keep hot connections warm.
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		// Bound the connection-setup phases. Without these the only ceiling is the
		// per-request context, so a black-holed TCP connect or a TLS handshake to a
		// wedged host ties up a checker slot for the full request timeout.
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	hosts := hostTransport{defaultTransport: transport, perHost: make(map[string]*http.Transport)}
	for host, path := range caFiles {
		u, err := url.Parse("https://" + host)
		if err != nil || u.Hostname() == "" || u.Host != host || u.User != nil || u.Path != "" {
			return nil, fmt.Errorf("invalid tls_ca_files host %q", host)
		}
		pem, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read private CA for %s: %w", host, err)
		}
		roots, err := x509.SystemCertPool()
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no CA certificates for %s", host)
		}
		t := transport.Clone()
		t.TLSClientConfig = &tls.Config{RootCAs: roots}
		hosts.perHost[strings.ToLower(strings.TrimSuffix(host, ":443"))] = t
	}
	return &http.Client{
		Timeout:   0, // per-request context handles timeouts
		Transport: hosts,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}, nil
}

type hostTransport struct {
	defaultTransport *http.Transport
	perHost          map[string]*http.Transport
}

func (t hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme == "https" {
		if override := t.perHost[strings.ToLower(strings.TrimSuffix(r.URL.Host, ":443"))]; override != nil {
			return override.RoundTrip(r)
		}
	}
	return t.defaultTransport.RoundTrip(r)
}
