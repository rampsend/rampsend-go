package rampsend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "rs_live_secretvalue123"

type recorded struct {
	method, path, query string
	header              http.Header
	body                string
}

type fakeAPI struct {
	mu    sync.Mutex
	reqs  []recorded
	reply func(n int, r *http.Request) (int, http.Header, string)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	n := len(f.reqs)
	f.reqs = append(f.reqs, recorded{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Clone(), string(b)})
	f.mu.Unlock()
	status, h, body := 200, http.Header{}, "{}"
	if f.reply != nil {
		status, h, body = f.reply(n, r)
	}
	for k, vs := range h {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func newTestClient(t *testing.T, api http.Handler, opts ...Option) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	c := NewClient(testKey, append([]Option{WithBaseURL(srv.URL + "/api/v1")}, opts...)...)
	if err := c.Err(); err != nil {
		t.Fatal(err)
	}
	return c, srv
}

// noSleep records waits instead of sleeping.
func noSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	old := sleepFn
	sleepFn = func(ctx context.Context, d time.Duration) error { waits = append(waits, d); return ctx.Err() }
	t.Cleanup(func() { sleepFn = old })
	return &waits
}

func TestEveryOperationRoutes(t *testing.T) {
	plain := 0
	for _, op := range generatedOps {
		if !strings.HasSuffix(op.id, "/all") {
			plain++
		}
	}
	if plain != generatedOpCount {
		t.Fatalf("table has %d operations, manifest %d", plain, generatedOpCount)
	}
	for _, op := range generatedOps {
		t.Run(op.id, func(t *testing.T) {
			api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) { return 200, nil, op.resp }}
			c, _ := newTestClient(t, api)
			if err := op.call(c); err != nil {
				t.Fatalf("call: %v", err)
			}
			if len(api.reqs) == 0 {
				t.Fatal("no request")
			}
			r := api.reqs[0]
			if r.method != op.method || r.path != "/api/v1"+op.path {
				t.Fatalf("got %s %s, want %s /api/v1%s", r.method, r.path, op.method, op.path)
			}
			if r.header.Get("Authorization") != "Bearer "+testKey {
				t.Fatal("missing auth header")
			}
			if !strings.HasPrefix(r.header.Get("User-Agent"), "rampsend-go/") {
				t.Fatal("missing user agent")
			}
			if got := r.header.Get("Idempotency-Key") != ""; got != op.idempotent {
				t.Fatalf("idempotency key sent = %v, want %v", got, op.idempotent)
			}
		})
	}
}

func TestPathParamsAreEscaped(t *testing.T) {
	api := &fakeAPI{}
	c, _ := newTestClient(t, api)
	if _, err := c.Emails.Get(ctx, "a/../b?x=1#y"); err != nil {
		t.Fatal(err)
	}
	if got := api.reqs[0].path; got != "/api/v1/emails/a%2F..%2Fb%3Fx=1%23y" {
		t.Fatalf("path = %q", got)
	}
	for _, bad := range []string{"", ".", ".."} {
		if _, err := c.Emails.Get(ctx, bad); err == nil {
			t.Fatalf("id %q accepted", bad)
		}
	}
	if len(api.reqs) != 1 {
		t.Fatal("bad ids reached the server")
	}
}

func TestQueryParams(t *testing.T) {
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) { return 200, nil, `{"data":[],"next_cursor":null}` }}
	c, _ := newTestClient(t, api)
	_, err := c.Emails.List(ctx, &EmailsListParams{Limit: Int(10), Status: String("delivered&x=1")})
	if err != nil {
		t.Fatal(err)
	}
	if q := api.reqs[0].query; q != "limit=10&status=delivered%26x%3D1" {
		t.Fatalf("query = %q", q)
	}
}

func TestRetries(t *testing.T) {
	type tc struct {
		name    string
		status  int
		code    string
		retryAt string
		call    func(*Client) error
		tries   int
	}
	post := func(c *Client) error { _, err := c.Lists.Create(ctx, &ListsCreateRequest{Name: "x"}); return err }
	postIdem := func(c *Client) error { _, err := c.Emails.Send(ctx, &SendEmailRequest{}); return err }
	get := func(c *Client) error { _, err := c.Account.Get(ctx); return err }
	cases := []tc{
		{"429 rate_limited retried", 429, "rate_limited", "", post, 3},
		{"429 recipient_rate_limited retried", 429, "recipient_rate_limited", "1", post, 3},
		{"429 Retry-After over 60s not retried", 429, "rate_limited", "61", get, 1},
		{"429 daily quota never retried", 429, "daily_limit_reached", "", get, 1},
		{"429 plan quota never retried", 429, "plan_limit_reached", "1", postIdem, 1},
		{"429 trial quota never retried", 429, "trial_limit_reached", "", get, 1},
		{"429 agent limit never retried", 429, "agent_subscribe_limit", "", get, 1},
		{"503 service_unavailable retried", 503, "service_unavailable", "2", post, 3},
		{"409 idempotency_conflict retried", 409, "idempotency_conflict", "", postIdem, 3},
		{"409 other conflict not retried", 409, "email_locked", "", postIdem, 1},
		{"500 on GET retried", 500, "internal_error", "", get, 3},
		{"502 on idempotent POST retried", 502, "", "", postIdem, 3},
		{"500 on POST without idempotency not retried", 500, "internal_error", "", post, 1},
		{"400 not retried", 400, "invalid_body", "", get, 1},
		{"401 not retried", 401, "invalid_api_key", "", get, 1},
		{"422 not retried", 422, "validation_error", "", postIdem, 1},
		{"402 allowance never retried", 402, "allowance_exhausted", "", get, 1},
		{"503 storage_unavailable on GET retried", 503, "storage_unavailable", "", get, 3},
		{"503 storage_unavailable on POST not retried", 503, "storage_unavailable", "", post, 1},
		{"504 without a code on POST not retried", 504, "", "", post, 1},
		{"429 upload quota never retried", 429, "upload_limit_reached", "", postIdem, 1},
		{"Retry-After overflowing int64 not retried", 429, "rate_limited", "10000000000000000000000", get, 1},
		{"huge Retry-After not retried", 429, "rate_limited", "10000000000", get, 1},
		{"unreadable Retry-After not retried", 429, "rate_limited", "abc", get, 1},
		{"negative Retry-After not retried", 503, "service_unavailable", "-5", get, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			waits := noSleep(t)
			api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) {
				h := http.Header{}
				if c.retryAt != "" {
					h.Set("Retry-After", c.retryAt)
				}
				return c.status, h, fmt.Sprintf(`{"code":%q,"title":"t","status":%d}`, c.code, c.status)
			}}
			cl, _ := newTestClient(t, api)
			err := c.call(cl)
			var apiErr *Error
			if !errors.As(err, &apiErr) || apiErr.StatusCode != c.status {
				t.Fatalf("err = %v", err)
			}
			if len(api.reqs) != c.tries {
				t.Fatalf("%d requests, want %d", len(api.reqs), c.tries)
			}
			if c.tries > 1 && c.retryAt != "" {
				want := time.Duration(0)
				fmt.Sscan(c.retryAt, &want)
				for _, w := range *waits {
					if w != want*time.Second {
						t.Fatalf("waited %v, want Retry-After %v", w, want*time.Second)
					}
				}
			}
			for _, w := range *waits {
				if w > 60*time.Second {
					t.Fatalf("waited %v", w)
				}
			}
		})
	}
}

func TestRetryCountOptions(t *testing.T) {
	noSleep(t)
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) { return 500, nil, `{"code":"internal_error"}` }}
	c, _ := newTestClient(t, api, WithMaxRetries(0))
	_, _ = c.Account.Get(ctx)
	if len(api.reqs) != 1 {
		t.Fatalf("%d requests", len(api.reqs))
	}
	_, _ = c.Account.Get(ctx, WithMaxRetries(1))
	if len(api.reqs) != 3 {
		t.Fatalf("%d requests", len(api.reqs))
	}
}

func TestBackoffIsBounded(t *testing.T) {
	for a := 0; a < 10; a++ {
		for i := 0; i < 50; i++ {
			if d := backoff(a); d < 0 || d > 8*time.Second {
				t.Fatalf("backoff(%d) = %v", a, d)
			}
		}
	}
}

func TestNetworkErrorRetriedOnlyWhenSafe(t *testing.T) {
	noSleep(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer srv.Close()
	c := NewClient(testKey, WithBaseURL(srv.URL))
	_, err := c.Lists.Create(ctx, &ListsCreateRequest{Name: "x"})
	if !IsConnection(err) || kindOf(err) != KindConnection || asError(err).Code != CodeNetworkError || hits.Load() != 1 {
		t.Fatalf("err=%v hits=%d", err, hits.Load())
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("key in error")
	}
	hits.Store(0)
	_, err = c.Account.Get(ctx)
	if !IsConnection(err) || hits.Load() != 3 {
		t.Fatalf("err=%v hits=%d", err, hits.Load())
	}
}

func TestIdempotencyKeyReusedAcrossRetries(t *testing.T) {
	noSleep(t)
	api := &fakeAPI{reply: func(n int, _ *http.Request) (int, http.Header, string) {
		if n < 2 {
			return 503, nil, `{"code":"service_unavailable"}`
		}
		return 200, nil, `{"id":"e1"}`
	}}
	c, _ := newTestClient(t, api)
	if _, err := c.Emails.Send(ctx, &SendEmailRequest{From: "a@b.co", To: "c@d.co", Subject: "s"}); err != nil {
		t.Fatal(err)
	}
	k := api.reqs[0].header.Get("Idempotency-Key")
	if len(k) != 36 || k[14] != '4' {
		t.Fatalf("key %q is not a UUID v4", k)
	}
	for _, r := range api.reqs {
		if r.header.Get("Idempotency-Key") != k {
			t.Fatal("key changed between retries")
		}
		if r.body != api.reqs[0].body || r.body == "" {
			t.Fatal("body not resent")
		}
	}
	_, _ = c.Emails.Send(ctx, &SendEmailRequest{})
	if api.reqs[3].header.Get("Idempotency-Key") == k {
		t.Fatal("key reused across calls")
	}
	_, _ = c.Emails.Send(ctx, &SendEmailRequest{}, WithIdempotencyKey("order-42"))
	if api.reqs[4].header.Get("Idempotency-Key") != "order-42" {
		t.Fatal("explicit key ignored")
	}
	for _, bad := range []string{"", "flow:x", "a\nb", strings.Repeat("a", 256), " lead"} {
		if _, err := c.Emails.Send(ctx, &SendEmailRequest{}, WithIdempotencyKey(bad)); err == nil {
			t.Fatalf("key %q accepted", bad)
		}
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	var leaked string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
		w.WriteHeader(200)
	}))
	defer target.Close()
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) {
		return 307, http.Header{"Location": {target.URL + "/steal"}}, ""
	}}
	c, _ := newTestClient(t, api)
	_, err := c.Account.Get(ctx)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 307 || apiErr.Kind() != KindOther || apiErr.Code != CodeUnexpectedRedirect {
		t.Fatalf("err = %v", err)
	}
	if leaked != "" {
		t.Fatal("followed the redirect")
	}
	// The caller's own http.Client is not modified.
	hc := &http.Client{}
	_ = NewClient(testKey, WithHTTPClient(hc))
	if hc.CheckRedirect != nil {
		t.Fatal("caller's client was changed")
	}
}

func TestBaseURLRules(t *testing.T) {
	for _, u := range []string{"http://api.example.com", "ftp://x", "https://user:pw@x.com", "https://x.com?a=1", "://", "javascript:alert(1)"} {
		if NewClient(testKey, WithBaseURL(u)).Err() == nil {
			t.Fatalf("%q accepted", u)
		}
	}
	for _, u := range []string{"https://api.example.com/v1", "http://localhost:3000", "http://127.0.0.1:8080/api", "http://[::1]:80"} {
		if err := NewClient(testKey, WithBaseURL(u)).Err(); err != nil {
			t.Fatalf("%q refused: %v", u, err)
		}
	}
	c := NewClient(testKey, WithBaseURL("http://api.example.com"))
	if _, err := c.Account.Get(ctx); err == nil {
		t.Fatal("request ran with a bad base URL")
	}
}

func TestKeyRules(t *testing.T) {
	t.Setenv("RAMPSEND_API_KEY", "")
	if NewClient("").Err() == nil {
		t.Fatal("empty key accepted")
	}
	for _, k := range []string{"rs live", "rs\nlive", "rs\x00", "rs_é"} {
		if NewClient(k).Err() == nil {
			t.Fatalf("%q accepted", k)
		}
	}
	t.Setenv("RAMPSEND_API_KEY", "rs_live_env")
	if NewClient("").Err() != nil {
		t.Fatal("env key not read")
	}
}

func TestKeyIsNeverPrinted(t *testing.T) {
	c := NewClient(testKey)
	for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
		if s := fmt.Sprintf(f, c); strings.Contains(s, "secretvalue") || strings.Contains(s, fmt.Sprintf("%x", "secretvalue")) {
			t.Fatalf("%s printed the key: %s", f, s)
		}
	}
	for _, f := range []string{"%v", "%+v", "%#v"} {
		if s := fmt.Sprintf(f, *c.cfg); strings.Contains(s, "secretvalue") {
			t.Fatalf("config %s printed the key", f)
		}
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), "secretvalue") {
		t.Fatal("json printed the key")
	}
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) {
		return 401, nil, `{"code":"invalid_api_key","detail":"The API key is invalid."}`
	}}
	c2, _ := newTestClient(t, api)
	_, err := c2.Account.Get(ctx)
	if strings.Contains(err.Error(), "secretvalue") || strings.Contains(fmt.Sprintf("%+v", err), "secretvalue") {
		t.Fatal("key in error")
	}
}

func TestHeadersCantOverrideAuth(t *testing.T) {
	for _, h := range []string{"Authorization", "authorization", "Idempotency-Key", "Host", "Cookie", "Content-Type", "User-Agent", "If-Match", "X-Batch-Validation"} {
		if NewClient(testKey, WithHeader(h, "x")).Err() == nil {
			t.Fatalf("%s accepted", h)
		}
	}
	if NewClient(testKey, WithHeader("X-Test", "a\r\nInjected: 1")).Err() == nil {
		t.Fatal("CRLF accepted")
	}
	api := &fakeAPI{}
	c, _ := newTestClient(t, api, WithHeader("X-Trace", "t1"))
	_, err := c.Account.Get(ctx, WithHeader("Authorization", "Bearer other"))
	if err == nil {
		t.Fatal("per-request Authorization accepted")
	}
	_, _ = c.Account.Get(ctx, WithHeader("X-Other", "o"))
	r := api.reqs[0]
	if r.header.Get("X-Trace") != "t1" || r.header.Get("X-Other") != "o" || r.header.Get("Authorization") != "Bearer "+testKey {
		t.Fatalf("headers = %v", r.header)
	}
}

func TestErrorDecoding(t *testing.T) {
	api := &fakeAPI{reply: func(n int, _ *http.Request) (int, http.Header, string) {
		switch n {
		case 0:
			return 404, http.Header{"X-Request-Id": {"req_1"}}, `{"type":"https://x/errors/not_found","title":"Not found","status":404,"detail":"No email with that id.","code":"not_found","error":"No email with that id."}`
		case 1:
			return 409, nil, `{"code":"confirm_required","title":"Confirm","confirm_token":"tok_1234567890","summary":{"text":"Send to 3 people"}}`
		case 2:
			return 429, http.Header{"Retry-After": {"120"}}, `{"code":"daily_limit_reached"}`
		case 3:
			return 403, nil, `not json`
		default:
			return 429, http.Header{"Retry-After": {"100"}}, `{"code":"rate_limited"}`
		}
	}}
	c, _ := newTestClient(t, api)
	_, err := c.Emails.Get(ctx, "e1")
	var e *Error
	if !errors.As(err, &e) || !IsNotFound(err) || e.RequestID != "req_1" || e.Message != "No email with that id." || e.Kind() != KindNotFound || e.Code != "not_found" {
		t.Fatalf("err = %#v", err)
	}
	if !strings.Contains(err.Error(), "not_found") || !strings.Contains(err.Error(), "req_1") {
		t.Fatalf("message = %s", err)
	}
	_, err = c.Threads.Reply(ctx, "t1", &ThreadsReplyRequest{})
	if !IsConfirmationRequired(err) || !errors.As(err, &e) || e.ConfirmToken != "tok_1234567890" || !strings.Contains(string(e.Summary), "3 people") {
		t.Fatalf("err = %#v", err)
	}
	if len(api.reqs) != 2 {
		t.Fatal("confirmation was retried or auto-confirmed")
	}
	_, err = c.Account.Get(ctx)
	if !IsQuotaExceeded(err) || !IsRateLimited(err) || !errors.As(err, &e) || e.RetryAfter != 120*time.Second {
		t.Fatalf("err = %v", err)
	}
	_, err = c.Account.Get(ctx)
	if !IsPermission(err) || !errors.As(err, &e) || e.Body != nil {
		t.Fatalf("err = %v", err)
	}
	_, err = c.Account.Get(ctx)
	if !IsRateLimited(err) {
		t.Fatalf("err = %v", err)
	}
}

func TestForwardCompatibleDecoding(t *testing.T) {
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) {
		return 200, nil, `{"id":"e1","status":"a_brand_new_status","brand_new_field":{"x":[1,2]},"to":"a@b.co"}`
	}}
	c, _ := newTestClient(t, api)
	e, err := c.Emails.Get(ctx, "e1")
	if err != nil {
		t.Fatalf("decoding failed: %v", err)
	}
	if e.ID != "e1" {
		t.Fatalf("got %+v", e)
	}
}

func TestTimeoutError(t *testing.T) {
	noSleep(t)
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(block)
	c := NewClient(testKey, WithBaseURL(srv.URL), WithTimeout(50*time.Millisecond), WithMaxRetries(0))
	_, err := c.Account.Get(ctx)
	var ce *Error
	if !errors.As(err, &ce) || !ce.Timeout() || ce.Code != CodeTimeout || ce.Kind() != KindTimeout || !IsTimeout(err) {
		t.Fatalf("err = %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.Account.Get(cctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestOversizedResponseRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		chunk := strings.Repeat(" ", 1<<20)
		for i := 0; i < 51; i++ {
			_, _ = io.WriteString(w, chunk)
		}
	}))
	defer srv.Close()
	c := NewClient(testKey, WithBaseURL(srv.URL), WithMaxRetries(0))
	if _, err := c.Account.Get(ctx); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestCursorAutoPaging(t *testing.T) {
	api := &fakeAPI{reply: func(n int, r *http.Request) (int, http.Header, string) {
		switch r.URL.Query().Get("cursor") {
		case "":
			return 200, nil, `{"data":[{"id":"1"},{"id":"2"}],"next_cursor":"c2"}`
		case "c2":
			return 200, nil, `{"data":[{"id":"3"}],"next_cursor":null}`
		}
		return 500, nil, `{}`
	}}
	c, _ := newTestClient(t, api)
	var ids []string
	for e, err := range c.Emails.ListAll(ctx, &EmailsListParams{Limit: Int(2)}).All() {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, e.ID)
	}
	if strings.Join(ids, ",") != "1,2,3" || len(api.reqs) != 2 {
		t.Fatalf("ids=%v reqs=%d", ids, len(api.reqs))
	}
	if !strings.Contains(api.reqs[1].query, "limit=2") {
		t.Fatal("params not kept across pages")
	}
}

func TestAutoPagingStopsOnRepeatedCursor(t *testing.T) {
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) {
		return 200, nil, `{"data":[{"id":"x"}],"next_cursor":"same"}`
	}}
	c, _ := newTestClient(t, api)
	it := c.Emails.ListAll(ctx, nil)
	n := 0
	for it.Next() {
		n++
	}
	if it.Err() != nil || n > 3 {
		t.Fatalf("n=%d err=%v", n, it.Err())
	}
}

func TestPageAutoPaging(t *testing.T) {
	api := &fakeAPI{reply: func(n int, r *http.Request) (int, http.Header, string) {
		p := r.URL.Query().Get("page")
		if p == "" || p == "3" {
			return 200, nil, `{"data":[{"id":"a"}],"page":3,"has_more":true}`
		}
		return 200, nil, `{"data":[{"id":"b"}],"page":4,"has_more":false}`
	}}
	c, _ := newTestClient(t, api)
	it := c.Profiles.ListAll(ctx, &ProfilesListParams{Page: Int(3)})
	var got []string
	for it.Next() {
		got = append(got, it.Current().ID)
	}
	if it.Err() != nil || strings.Join(got, "") != "ab" || api.reqs[1].query != "page=4" {
		t.Fatalf("got=%v err=%v q=%s", got, it.Err(), api.reqs[1].query)
	}
}

func TestAutoPagingError(t *testing.T) {
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) { return 404, nil, `{"code":"not_found"}` }}
	c, _ := newTestClient(t, api)
	it := c.Emails.ListAll(ctx, nil)
	if it.Next() || !IsNotFound(it.Err()) {
		t.Fatalf("err = %v", it.Err())
	}
}

func TestOptionPlacement(t *testing.T) {
	if NewClient(testKey, WithIdempotencyKey("k1")).Err() == nil {
		t.Fatal("per-call option accepted on the client")
	}
	if NewClient(testKey, WithIfMatch("x")).Err() == nil {
		t.Fatal("operation header option accepted on the client")
	}
	api := &fakeAPI{}
	c, _ := newTestClient(t, api)
	if _, err := c.Account.Get(ctx, WithBaseURL("https://other.example")); err == nil {
		t.Fatal("client-only option accepted per call")
	}
	if _, err := c.Account.Get(ctx, WithIfMatch("2026-01-01")); err == nil {
		t.Fatal("If-Match accepted on an operation without it")
	}
	if _, err := c.Account.Get(ctx, WithIdempotencyKey("k1")); err == nil {
		t.Fatal("Idempotency-Key accepted on an operation without it")
	}
	if len(api.reqs) != 0 {
		t.Fatal("refused calls reached the server")
	}
	// Per-call timeout and retries apply.
	if _, err := c.Account.Get(ctx, WithTimeout(time.Second), WithMaxRetries(0), WithHeader("X-Call", "1")); err != nil {
		t.Fatal(err)
	}
	if api.reqs[0].header.Get("X-Call") != "1" {
		t.Fatal("per-call header missing")
	}
}

func TestOperationHeaderOptions(t *testing.T) {
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) { return 200, nil, `{"data":[]}` }}
	c, _ := newTestClient(t, api)
	if _, err := c.Emails.Batch.Send(ctx, []BatchEmail{}, WithBatchValidation(BatchValidationPermissive)); err != nil {
		t.Fatal(err)
	}
	if got := api.reqs[0].header.Get("X-Batch-Validation"); got != "permissive" {
		t.Fatalf("X-Batch-Validation = %q", got)
	}
	if _, err := c.Automations.SaveDraft(ctx, "f1", &AutomationsSaveDraftRequest{}, WithIfMatch("2026-12-01T00:00:00Z")); err != nil {
		t.Fatal(err)
	}
	if got := api.reqs[1].header.Get("If-Match"); got != "2026-12-01T00:00:00Z" {
		t.Fatalf("If-Match = %q", got)
	}
	if _, err := c.Automations.SaveDraft(ctx, "f1", nil, WithIfMatch("a\r\nX: y")); err == nil {
		t.Fatal("CRLF accepted in an operation header")
	}
}

func TestBaseURLFromEnv(t *testing.T) {
	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Setenv("RAMPSEND_BASE_URL", srv.URL+"/api/v1")
	c := NewClient(testKey)
	if _, err := c.Account.Get(ctx); err != nil || len(api.reqs) != 1 || api.reqs[0].path != "/api/v1/account" {
		t.Fatalf("err=%v reqs=%d", err, len(api.reqs))
	}
	t.Setenv("RAMPSEND_BASE_URL", "http://api.example.com")
	if NewClient(testKey).Err() == nil {
		t.Fatal("http base URL from the environment accepted")
	}
	if NewClient(testKey, WithBaseURL(srv.URL)).Err() == nil {
		t.Fatal("a bad RAMPSEND_BASE_URL must still be reported")
	}
}

func TestDefaults(t *testing.T) {
	c := NewClient(testKey)
	if c.cfg.timeout != 30*time.Second || c.cfg.maxRetries != 2 || c.cfg.baseURL.String() != DefaultBaseURL {
		t.Fatalf("defaults: %v %d %s", c.cfg.timeout, c.cfg.maxRetries, c.cfg.baseURL)
	}
	if NewClient(testKey, WithMaxRetries(50)).cfg.maxRetries != 5 {
		t.Fatal("retries not capped at 5")
	}
	if c.cfg.userAgent != "rampsend-go/"+Version || Version != "0.1.0" || APIVersion == "" {
		t.Fatal("version constants")
	}
}

func TestRequestBodyLimit(t *testing.T) {
	api := &fakeAPI{}
	c, _ := newTestClient(t, api)
	big := strings.Repeat("a", MaxRequestBodyBytes)
	_, err := c.Emails.Send(ctx, &SendEmailRequest{From: "a@b.co", To: "c@d.co", Subject: "s", HTML: &big})
	var e *Error
	if !errors.As(err, &e) || e.Code != CodePayloadTooLarge || !IsValidation(err) {
		t.Fatalf("err = %v", err)
	}
	if len(api.reqs) != 0 {
		t.Fatal("oversized body was sent")
	}
}

func TestQueryEncoding(t *testing.T) {
	api := &fakeAPI{reply: func(int, *http.Request) (int, http.Header, string) { return 200, nil, `{"data":[],"next_cursor":null}` }}
	c, _ := newTestClient(t, api)
	_, err := c.Emails.List(ctx, &EmailsListParams{Tag: map[string]string{"plan": "pro", "a b": "x&y"}})
	if err != nil {
		t.Fatal(err)
	}
	if q := api.reqs[0].query; q != "tag%5Ba+b%5D=x%26y&tag%5Bplan%5D=pro" {
		t.Fatalf("deepObject query = %q", q)
	}
	// form + explode arrays repeat the name (no array query parameter exists today,
	// so the encoder the generator uses is checked directly).
	q := url.Values{}
	for _, v := range []string{"a", "b"} {
		q.Add("to", v)
	}
	if q.Encode() != "to=a&to=b" {
		t.Fatal(q.Encode())
	}
}

func TestPaginationAfterStyle(t *testing.T) {
	api := &fakeAPI{reply: func(n int, r *http.Request) (int, http.Header, string) {
		if r.URL.Query().Get("after") == "" {
			return 200, nil, `{"data":[{"id":"p1"}],"next_cursor":"p1"}`
		}
		return 200, nil, `{"data":[{"id":"p2"}],"next_cursor":null}`
	}}
	c, _ := newTestClient(t, api)
	var got []string
	for p, err := range c.Segments.Profiles.ListAll(ctx, "s1", nil).All() {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, p.ID)
	}
	if strings.Join(got, ",") != "p1,p2" || api.reqs[1].query != "after=p1" {
		t.Fatalf("got=%v q=%s", got, api.reqs[1].query)
	}
}

func TestResponseHookNeverSeesKeyAndOnlyFinal(t *testing.T) {
	noSleep(t)
	api := &fakeAPI{reply: func(n int, r *http.Request) (int, http.Header, string) {
		if n == 0 {
			return 429, nil, `{"code":"rate_limited"}`
		}
		return 200, nil, `{}`
	}}
	c, _ := newTestClient(t, api)
	var seen []*http.Response
	if _, err := c.Account.Get(ctx, WithResponseHook(func(r *http.Response) { seen = append(seen, r) })); err != nil {
		t.Fatal(err)
	}
	if len(api.reqs) != 2 || len(seen) != 1 || seen[0].StatusCode != 200 {
		t.Fatalf("requests=%d hook calls=%d", len(api.reqs), len(seen))
	}
	dump := fmt.Sprintf("%+v %v", seen[0].Request.Header, seen[0].Request)
	if strings.Contains(dump, testKey) || seen[0].Request.Header.Get("Authorization") != "Bearer rs_…redacted" {
		t.Fatalf("hook saw the key: %s", dump)
	}
	if api.reqs[1].header.Get("Authorization") != "Bearer "+testKey {
		t.Fatal("the real request lost its key")
	}
}

func TestPageAutoPagingStopsOnEmptyPage(t *testing.T) {
	api := &fakeAPI{reply: func(n int, r *http.Request) (int, http.Header, string) {
		return 200, nil, `{"data":[],"page":1,"has_more":true}`
	}}
	c, _ := newTestClient(t, api)
	it := c.Profiles.ListAll(ctx, nil)
	for it.Next() {
	}
	if it.Err() != nil || len(api.reqs) != 1 {
		t.Fatalf("requests=%d err=%v", len(api.reqs), it.Err())
	}
}
