package checker

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultRateLimitRetryDelay = 5 * time.Second
	maxRateLimitRetryDelay     = 30 * time.Second
)

// Each check has a private request schedule. Status failures stay attached to
// their model rows, and later model probes continue under the same rate limit.
type stationTransport struct {
	next                http.RoundTripper
	interval            time.Duration
	mu                  sync.Mutex
	earliest            time.Time
	retried429          bool
	responsesStreamOnly bool
}

func (e *Engine) stationResponsesStreamOnly() bool {
	if e == nil || e.Client == nil {
		return false
	}
	t, ok := e.Client.Transport.(*stationTransport)
	if !ok {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.responsesStreamOnly
}

func (e *Engine) markStationResponsesStreamOnly() {
	if e == nil || e.Client == nil {
		return
	}
	t, ok := e.Client.Transport.(*stationTransport)
	if !ok {
		return
	}
	t.mu.Lock()
	t.responsesStreamOnly = true
	t.mu.Unlock()
}

// ForStation isolates a single station's check from the shared proxy client.
func (e Engine) ForStation() *Engine {
	if _, ok := e.Client.Transport.(*stationTransport); ok {
		return &e
	}
	client := *e.Client
	// A planned diagnostic attempt must not silently issue extra redirect hops.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = &stationTransport{next: base, interval: e.RequestInterval}
	e.Client = &client
	return &e
}

func rateLimitRetryDelay(header string, interval time.Duration, now time.Time) (time.Duration, bool) {
	delay := max(defaultRateLimitRetryDelay, interval)
	if header != "" {
		if seconds, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
			if seconds < 0 || seconds > int(maxRateLimitRetryDelay/time.Second) {
				return 0, false
			}
			delay = time.Duration(seconds) * time.Second
		} else if retryAt, err := http.ParseTime(header); err == nil {
			delay = retryAt.Sub(now)
			if delay < 0 {
				delay = 0
			}
		} else {
			return 0, false
		}
	}
	if delay < interval {
		delay = interval
	}
	return delay, delay <= maxRateLimitRetryDelay
}

func (t *stationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delay := time.Until(t.earliest)
	if req.Context().Err() != nil || (delay > 0 && !waitInterval(req.Context(), delay)) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, req.Context().Err()
	}
	t.earliest = time.Now().Add(t.interval)
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if !t.retried429 && (req.Body == nil || req.GetBody != nil) {
			delay, retry := rateLimitRetryDelay(resp.Header.Get("Retry-After"), t.interval, time.Now())
			if retry {
				var retryBody io.ReadCloser
				if req.Body != nil {
					var bodyErr error
					retryBody, bodyErr = req.GetBody()
					if bodyErr != nil {
						retry = false
					}
				}
				if retry {
					resp.Body.Close()
					t.retried429 = true
					if !waitInterval(req.Context(), delay) {
						if retryBody != nil {
							retryBody.Close()
						}
						return nil, req.Context().Err()
					}
					t.earliest = time.Now().Add(t.interval)
					retryReq := req.Clone(req.Context())
					retryReq.Body = retryBody
					resp, err = t.next.RoundTrip(retryReq)
					if err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return resp, err
}
