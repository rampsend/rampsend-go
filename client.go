// Package rampsend is the official Go client for the Rampsend API.
//
//	client := rampsend.NewClient("rs_live_...")
//	sent, err := client.Emails.Send(ctx, &rampsend.SendEmailRequest{...})
//
// The client is safe for concurrent use.
package rampsend

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// DefaultBaseURL is the API's base URL.
const DefaultBaseURL = "https://app.rampsend.com/api/v1"

const (
	defaultTimeout    = 30 * time.Second
	defaultMaxRetries = 2
	maxMaxRetries     = 5
)

// apiKey holds the secret key. It redacts itself in every fmt verb so it can't leak
// into logs by accident.
type apiKey struct{ v string }

func (k apiKey) String() string             { return redact(k.v) }
func (k apiKey) GoString() string           { return redact(k.v) }
func (k apiKey) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redact(k.v))) }

// MarshalJSON keeps the key out of any JSON a caller might make of the client.
func (k apiKey) MarshalJSON() ([]byte, error) { return []byte(`"` + redact(k.v) + `"`), nil }

func redact(k string) string {
	if k == "" {
		return "[no key]"
	}
	return "rs_…redacted"
}

// config is the client's settings. Kept unexported so the key never prints.
type config struct {
	key        *apiKey // a pointer so even reflection-based printing shows only an address
	baseURL    *url.URL
	httpClient *http.Client
	maxRetries int
	timeout    time.Duration
	headers    http.Header
	userAgent  string
	err        error
}

// Option configures the client (pass it to NewClient) or a single call (pass it
// to any method). WithTimeout, WithMaxRetries and WithHeader work in both places;
// WithBaseURL and WithHTTPClient only on the client; WithIdempotencyKey,
// WithResponseHook and the operation header options (WithBatchValidation,
// WithIfMatch) only on a call. An option used in the wrong place makes the call
// (or, on the client, every call) return an error instead of being ignored.
type Option interface {
	apply(c *config, r *requestOptions) error
}

// RequestOption is an Option passed to one call. It is the same type as Option.
type RequestOption = Option

type option struct {
	name   string
	client func(*config) error
	call   func(*requestOptions) error
}

func (o option) apply(c *config, r *requestOptions) error {
	if c != nil {
		if o.client == nil {
			return fmt.Errorf("rampsend: %s is a per-call option, not a client option", o.name)
		}
		return o.client(c)
	}
	if o.call == nil {
		return fmt.Errorf("rampsend: %s can only be set on the client", o.name)
	}
	return o.call(r)
}

// WithBaseURL sets the API base URL (default DefaultBaseURL, or RAMPSEND_BASE_URL
// when set). It must use https; http is allowed only for localhost, 127.0.0.1 and
// [::1]. Client only.
func WithBaseURL(raw string) Option {
	return option{name: "WithBaseURL", client: func(c *config) error {
		u, err := parseBaseURL(raw)
		if err != nil {
			return err
		}
		c.baseURL = u
		return nil
	}}
}

// WithHTTPClient sets the HTTP client used for requests. The SDK copies it and
// turns off redirect following on the copy; the client you pass is not changed.
// Its Transport is kept as it is, so its TLS settings are yours to keep safe.
// Client only.
func WithHTTPClient(h *http.Client) Option {
	return option{name: "WithHTTPClient", client: func(c *config) error {
		if h != nil {
			c.httpClient = h
		}
		return nil
	}}
}

// WithMaxRetries sets how many times a failed request may be retried (0–5,
// default 2). Client or call.
func WithMaxRetries(n int) Option {
	n = max(0, min(n, maxMaxRetries))
	return option{
		name:   "WithMaxRetries",
		client: func(c *config) error { c.maxRetries = n; return nil },
		call:   func(r *requestOptions) error { r.maxRetries = &n; return nil },
	}
}

// WithTimeout sets the time limit for each attempt (default 30s). Zero means no
// per-attempt limit; the context still applies. Client or call.
func WithTimeout(d time.Duration) Option {
	if d < 0 {
		d = 0
	}
	return option{
		name:   "WithTimeout",
		client: func(c *config) error { c.timeout = d; return nil },
		call:   func(r *requestOptions) error { r.timeout = &d; return nil },
	}
}

// WithHeader adds a header to every request (on the client) or to one call.
// Authorization, Content-Type, User-Agent and the other headers the SDK manages
// can't be set this way.
func WithHeader(name, value string) Option {
	return option{
		name: "WithHeader",
		client: func(c *config) error {
			if err := checkHeader(name, value); err != nil {
				return err
			}
			c.headers.Add(name, value)
			return nil
		},
		call: func(r *requestOptions) error {
			if err := checkHeader(name, value); err != nil {
				return err
			}
			if r.headers == nil {
				r.headers = http.Header{}
			}
			r.headers.Add(name, value)
			return nil
		},
	}
}

// Client talks to the Rampsend API. Create one with NewClient and reuse it.
type Client struct {
	cfg *config
	services
}

// NewClient returns a client for the given API key. An empty key reads the
// RAMPSEND_API_KEY environment variable. Invalid options don't panic: the first
// request returns the error instead (see Err).
func NewClient(key string, opts ...Option) *Client {
	if key == "" {
		key = os.Getenv("RAMPSEND_API_KEY")
	}
	base, _ := url.Parse(DefaultBaseURL)
	cfg := &config{
		key:        &apiKey{key},
		baseURL:    base,
		httpClient: http.DefaultClient,
		maxRetries: defaultMaxRetries,
		timeout:    defaultTimeout,
		headers:    http.Header{},
		userAgent:  "rampsend-go/" + Version,
	}
	if env := os.Getenv("RAMPSEND_BASE_URL"); env != "" {
		if u, err := parseBaseURL(env); err != nil {
			cfg.err = fmt.Errorf("%w (from RAMPSEND_BASE_URL)", err)
		} else {
			cfg.baseURL = u
		}
	}
	for _, o := range opts {
		if o == nil {
			continue
		}
		if err := o.apply(cfg, nil); err != nil && cfg.err == nil {
			cfg.err = err
		}
	}
	if cfg.err == nil {
		cfg.err = checkKey(key)
	}
	// Never follow redirects: a redirect could carry the Authorization header to
	// another host. A 3xx answer becomes an error instead.
	hc := *cfg.httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	cfg.httpClient = &hc

	c := &Client{cfg: cfg}
	c.services = newServices(c)
	return c
}

// Err reports a configuration problem (bad key or base URL), or nil.
func (c *Client) Err() error { return c.cfg.err }

// String never shows the key.
func (c *Client) String() string {
	return fmt.Sprintf("rampsend.Client{baseURL: %s, key: %s}", c.cfg.baseURL, c.cfg.key)
}

// GoString never shows the key.
func (c *Client) GoString() string { return c.String() }

// Format never shows the key, whatever the verb.
func (c *Client) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(c.String())) }

func checkKey(k string) error {
	if k == "" {
		return errors.New("rampsend: missing API key (pass one to NewClient or set RAMPSEND_API_KEY)")
	}
	if len(k) > 512 {
		return errors.New("rampsend: API key is too long")
	}
	for _, r := range k {
		if r <= 0x20 || r >= 0x7f {
			return errors.New("rampsend: API key contains spaces or control characters")
		}
	}
	return nil
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" {
		return nil, errors.New("rampsend: invalid base URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Contains(raw, "@") {
		return nil, errors.New("rampsend: base URL can't carry credentials, a query or a fragment")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, errors.New("rampsend: base URL must use https (http is allowed only for localhost)")
		}
	default:
		return nil, errors.New("rampsend: base URL must use https")
	}
	return u, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Headers the SDK sets itself; callers can't override them.
var reservedHeaders = map[string]bool{
	"Authorization":       true,
	"Idempotency-Key":     true,
	"User-Agent":          true,
	"Accept":              true,
	"If-Match":            true, // WithIfMatch
	"X-Batch-Validation":  true, // WithBatchValidation
	"Content-Type":        true,
	"Content-Length":      true,
	"Host":                true,
	"Cookie":              true,
	"Proxy-Authorization": true,
	"Transfer-Encoding":   true,
	"Connection":          true,
}

func checkHeader(name, value string) error {
	if name == "" || len(name) > 128 {
		return errors.New("rampsend: invalid header name")
	}
	for _, r := range name {
		if !(r == '-' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			return errors.New("rampsend: invalid header name")
		}
	}
	if reservedHeaders[http.CanonicalHeaderKey(name)] {
		return fmt.Errorf("rampsend: the %s header is set by the SDK", http.CanonicalHeaderKey(name))
	}
	return checkHeaderValue(value)
}

func checkHeaderValue(value string) error {
	if len(value) > 4096 {
		return errors.New("rampsend: header value is too long")
	}
	for _, r := range value {
		if r < 0x20 && r != '\t' || r == 0x7f {
			return errors.New("rampsend: header value contains control characters")
		}
	}
	return nil
}
