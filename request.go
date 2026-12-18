package rampsend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxResponseBytes = 50 << 20
	// MaxRequestBodyBytes is the API's request size limit; larger bodies fail
	// before anything is sent.
	MaxRequestBodyBytes = 4_000_000
)

type requestOptions struct {
	idempotencyKey string
	headers        http.Header
	opHeaders      map[string]string // operation header options (WithIfMatch, ...)
	maxRetries     *int
	timeout        *time.Duration
	onResponse     func(*http.Response)
}

// WithIdempotencyKey sets the Idempotency-Key for an operation that takes one.
// Without it the SDK makes a random key per call and reuses it across retries.
// Call only.
func WithIdempotencyKey(key string) RequestOption {
	return option{name: "WithIdempotencyKey", call: func(o *requestOptions) error {
		if err := checkIdempotencyKey(key); err != nil {
			return err
		}
		o.idempotencyKey = key
		return nil
	}}
}

// WithResponseHook calls f once per call with the final HTTP response (e.g. to read
// rate-limit headers); answers that were retried are not passed. f gets a copy: the
// body is already consumed and its Request carries "Authorization: Bearer rs_…redacted",
// never the API key. Call only.
func WithResponseHook(f func(*http.Response)) RequestOption {
	return option{name: "WithResponseHook", call: func(o *requestOptions) error { o.onResponse = f; return nil }}
}

// opHeader is the base of the generated operation header options.
func opHeader(optName, header, value string) RequestOption {
	return option{name: optName, call: func(o *requestOptions) error {
		if err := checkHeaderValue(value); err != nil {
			return err
		}
		if o.opHeaders == nil {
			o.opHeaders = map[string]string{}
		}
		o.opHeaders[header] = value
		return nil
	}}
}

func checkIdempotencyKey(k string) error {
	if len(k) < 1 || len(k) > 255 {
		return errors.New("rampsend: Idempotency-Key must be 1-255 characters")
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x20 || k[i] > 0x7e {
			return errors.New("rampsend: Idempotency-Key must be printable ASCII")
		}
	}
	if k[0] == ' ' || k[len(k)-1] == ' ' {
		return errors.New("rampsend: Idempotency-Key can't start or end with a space")
	}
	if strings.HasPrefix(k, "flow:") {
		return errors.New("rampsend: Idempotency-Key can't start with \"flow:\"")
	}
	return nil
}

// op describes one API operation (filled in by generated code).
type op struct {
	method     string
	path       string // with {name} placeholders
	idempotent bool   // takes an Idempotency-Key
	retrySafe  bool
	headers    []string // the operation's own headers (set with their options)
	text       bool     // the answer is text (CSV), returned as a string; errors are still JSON
	longPoll   *longPoll
}

// longPoll describes an operation that holds the request open while it waits (manifest
// long_poll): the per-attempt timeout becomes the wait asked for + 15 s unless the call sets one.
type longPoll struct {
	param    string
	def, max int64
}

// longPollSlack is added to a long poll's wait to give the answer time to arrive.
const longPollSlack = 15 * time.Second

func (lp *longPoll) timeout(q url.Values) time.Duration {
	wait := lp.def
	if v := q.Get(lp.param); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			wait = n
		}
	}
	if wait < 0 {
		wait = 0
	}
	if lp.max > 0 && wait > lp.max {
		wait = lp.max
	}
	return time.Duration(wait)*time.Second + longPollSlack
}

// successDecoder is implemented by result types that read the answer themselves
// (TwoStep: a 202 with a confirm_token is a confirmation request, not the result).
type successDecoder interface {
	decodeSuccess(status int, body []byte) error
}

type call struct {
	pathParams map[string]string
	query      url.Values
	body       any
	hasBody    bool
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func buildPath(tmpl string, params map[string]string) (string, error) {
	var b strings.Builder
	for {
		i := strings.IndexByte(tmpl, '{')
		if i < 0 {
			b.WriteString(tmpl)
			return b.String(), nil
		}
		j := strings.IndexByte(tmpl[i:], '}')
		if j < 0 {
			return "", errors.New("rampsend: bad path template")
		}
		name := tmpl[i+1 : i+j]
		v, ok := params[name]
		if !ok || v == "" {
			return "", fmt.Errorf("rampsend: %s must not be empty", name)
		}
		if v == "." || v == ".." {
			return "", fmt.Errorf("rampsend: %s is not a valid id", name)
		}
		b.WriteString(tmpl[:i])
		b.WriteString(url.PathEscape(v))
		tmpl = tmpl[i+j+1:]
	}
}

// do runs one operation with retries and decodes a JSON answer into out (if non-nil).
func (c *Client) do(ctx context.Context, o op, cl call, out any, opts []RequestOption) error {
	if c.cfg.err != nil {
		return c.cfg.err
	}
	if ctx == nil {
		return errors.New("rampsend: nil context")
	}
	ro := requestOptions{}
	for _, f := range opts {
		if f == nil {
			continue
		}
		if err := f.apply(nil, &ro); err != nil {
			return err
		}
	}
	extra := http.Header{}
	for name, v := range ro.opHeaders {
		if !slices.Contains(o.headers, name) {
			return fmt.Errorf("rampsend: the %s header doesn't apply to %s %s", name, o.method, o.path)
		}
		extra.Set(name, v)
	}
	path, err := buildPath(o.path, cl.pathParams)
	if err != nil {
		return err
	}
	full := strings.TrimRight(c.cfg.baseURL.String(), "/") + path
	if len(cl.query) > 0 {
		full += "?" + cl.query.Encode()
	}

	var payload []byte
	if cl.hasBody {
		payload, err = json.Marshal(cl.body)
		if err != nil {
			return fmt.Errorf("rampsend: encoding request: %w", err)
		}
		if len(payload) > MaxRequestBodyBytes {
			return clientError(CodePayloadTooLarge, fmt.Sprintf("the request body is %d bytes; the API takes at most %d", len(payload), MaxRequestBodyBytes), nil)
		}
	}

	idemKey := ""
	if o.idempotent {
		idemKey = ro.idempotencyKey
		if idemKey == "" {
			if idemKey, err = newUUID(); err != nil {
				return fmt.Errorf("rampsend: making an idempotency key: %w", err)
			}
		}
	} else if ro.idempotencyKey != "" {
		return fmt.Errorf("rampsend: %s %s takes no Idempotency-Key", o.method, o.path)
	}
	retrySafe := o.retrySafe || idemKey != ""

	maxRetries := c.cfg.maxRetries
	if ro.maxRetries != nil {
		maxRetries = *ro.maxRetries
	}
	timeout := c.cfg.timeout
	if ro.timeout != nil {
		timeout = *ro.timeout
	} else if o.longPoll != nil {
		timeout = o.longPoll.timeout(cl.query)
	}
	accept := "application/json"
	if o.text {
		accept = "text/csv, application/json;q=0.5"
	}

	for attempt := 0; ; attempt++ {
		resp, body, err := c.attempt(ctx, timeout, o.method, full, accept, payload, cl.hasBody, idemKey, extra, ro.headers)
		if err != nil {
			var cerr *Error
			switch {
			case errors.As(err, &cerr):
				return cerr // invalid_response: retrying won't make the answer readable
			case ctx.Err() != nil:
				return transportError(ctx.Err())
			}
			cerr = transportError(err)
			if attempt < maxRetries && retrySafe {
				if serr := sleep(ctx, backoff(attempt)); serr != nil {
					return transportError(serr)
				}
				continue
			}
			return cerr
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			callHook(ro.onResponse, resp)
			if sp, ok := out.(*string); ok && o.text {
				*sp = string(body)
				return nil
			}
			if out == nil || len(bytes.TrimSpace(body)) == 0 {
				return nil
			}
			var err error
			if d, ok := out.(successDecoder); ok {
				err = d.decodeSuccess(resp.StatusCode, body)
			} else {
				err = json.Unmarshal(body, out)
			}
			if err != nil {
				e := clientError(CodeInvalidResponse, "the answer could not be read", err)
				e.StatusCode, e.RequestID = resp.StatusCode, resp.Header.Get("X-Request-Id")
				return e
			}
			return nil
		}
		retryAfter, hasRetryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		apiErr := decodeError(resp.StatusCode, body, resp.Header.Get("X-Request-Id"), retryAfter)
		if attempt < maxRetries && shouldRetry(apiErr, retrySafe, hasRetryAfter, retryAfter) {
			wait := backoff(attempt)
			if hasRetryAfter {
				wait = retryAfter
			}
			if serr := sleep(ctx, wait); serr != nil {
				return transportError(serr)
			}
			continue
		}
		callHook(ro.onResponse, resp)
		return apiErr
	}
}

// callHook hands the response hook a shallow copy whose Request has the key redacted.
func callHook(f func(*http.Response), resp *http.Response) {
	if f == nil {
		return
	}
	r2 := *resp
	if resp.Request != nil {
		req := resp.Request.Clone(context.Background())
		if req.Header.Get("Authorization") != "" {
			req.Header.Set("Authorization", "Bearer rs_…redacted")
		}
		req.Body, req.GetBody = nil, nil
		r2.Request = req
	}
	r2.Header = resp.Header.Clone()
	r2.Body = http.NoBody
	f(&r2)
}

// transportError turns a failure without an answer into an *Error.
func transportError(err error) *Error {
	var t interface{ Timeout() bool }
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &t) && t.Timeout()) {
		return clientError(CodeTimeout, "no answer in time", err)
	}
	if errors.Is(err, context.Canceled) {
		return clientError(CodeNetworkError, "the call was canceled", err)
	}
	return clientError(CodeNetworkError, scrub(err.Error()), err)
}

func (c *Client) attempt(ctx context.Context, timeout time.Duration, method, rawURL, accept string, payload []byte, hasBody bool, idemKey string, h1, h2 http.Header) (*http.Response, []byte, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var rd io.Reader
	if hasBody {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return nil, nil, err
	}
	for _, h := range []http.Header{c.cfg.headers, h1, h2} {
		for k, vs := range h {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.key.v)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", c.cfg.userAgent)
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := c.cfg.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(body) > maxResponseBytes {
		e := clientError(CodeInvalidResponse, "the answer is larger than the SDK reads", nil)
		e.StatusCode, e.RequestID = resp.StatusCode, resp.Header.Get("X-Request-Id")
		return nil, nil, e
	}
	return resp, body, nil
}

// alwaysRetry: the only codes retried on any call (sdks/CONVENTIONS.md §6.6).
var alwaysRetry = map[string]bool{
	"rate_limited":           true,
	"recipient_rate_limited": true,
	"service_unavailable":    true,
	"idempotency_conflict":   true,
}

func shouldRetry(e *Error, retrySafe, hasRetryAfter bool, retryAfter time.Duration) bool {
	if hasRetryAfter && retryAfter > 60*time.Second {
		return false
	}
	if quotaCodes[e.Code] {
		return false
	}
	if alwaysRetry[e.Code] {
		return true
	}
	// internal_error and any other 5xx: only when repeating the call is safe.
	return e.StatusCode >= 500 && retrySafe
}

// unreadableRetryAfter stands for a Retry-After that is present but can't be read (or
// overflows): treated as "too long", so the call is not retried (abuse control).
const unreadableRetryAfter = time.Duration(math.MaxInt64)

// parseRetryAfter reads Retry-After: absent → (0, false); seconds or an HTTP date →
// (wait, true); anything else (negative, garbage, overflow) → (unreadableRetryAfter, true).
func parseRetryAfter(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if isDigits(v) {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n > 86400 {
			return unreadableRetryAfter, true // overflow or absurdly long: never retried
		}
		return time.Duration(n) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return unreadableRetryAfter, true
}

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// backoff: exponential with full jitter, base 500 ms, cap 8 s.
func backoff(attempt int) time.Duration {
	ceil := 500 * time.Millisecond << min(attempt, 4)
	if ceil > 8*time.Second {
		ceil = 8 * time.Second
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(ceil)))
	if err != nil {
		return ceil / 2
	}
	return time.Duration(n.Int64())
}

// sleepFn is replaced in tests.
var sleepFn = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func sleep(ctx context.Context, d time.Duration) error { return sleepFn(ctx, d) }

func httpStatusText(code int) string { return http.StatusText(code) }

// Pointer helpers for optional request fields.

// String returns a pointer to v.
func String(v string) *string { return &v }

// Int returns a pointer to v.
func Int(v int64) *int64 { return &v }

// Float returns a pointer to v.
func Float(v float64) *float64 { return &v }

// Bool returns a pointer to v.
func Bool(v bool) *bool { return &v }

// addDeepObject encodes a map as name[key]=value pairs (OpenAPI deepObject style),
// keys in sorted order so requests are deterministic.
func addDeepObject(q url.Values, name string, m map[string]string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		q.Add(name+"["+k+"]", m[k])
	}
}
