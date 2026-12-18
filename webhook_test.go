package rampsend

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

var (
	whKey    = bytes.Repeat([]byte{7}, 32)
	whSecret = "whsec_" + base64.StdEncoding.EncodeToString(whKey)
	whOther  = "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	whBody   = []byte(`{"id":"evt_1","type":"email.delivered","created_at":"2026-12-18T10:00:00.000Z","api_version":"2026-12-07","workspace_id":"ws","test":false,"data":{"email_id":"e1"}}`)
	whNow    = time.Unix(1_800_000_000, 0)
)

func sign(key []byte, id string, ts int64, body []byte) string {
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "%s.%d.%s", id, ts, body)
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func whHeaders(sig string, ts int64) http.Header {
	h := http.Header{}
	h.Set("webhook-id", "evt_1")
	h.Set("webhook-timestamp", strconv.FormatInt(ts, 10))
	h.Set("webhook-signature", sig)
	return h
}

func at(t time.Time) WebhookOption { return withWebhookNow(func() time.Time { return t }) }

func TestVerifyWebhookValid(t *testing.T) {
	ts := whNow.Unix()
	h := whHeaders("v1,"+sign(whKey, "evt_1", ts, whBody), ts)
	ev, err := VerifyWebhook(whBody, h, whSecret, at(whNow))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ID != "evt_1" || ev.Type != "email.delivered" || !strings.Contains(string(ev.Data), "e1") || ev.Timestamp.Unix() != ts {
		t.Fatalf("event = %+v", ev)
	}
}

func TestVerifyWebhookRejects(t *testing.T) {
	ts := whNow.Unix()
	good := "v1," + sign(whKey, "evt_1", ts, whBody)
	cases := map[string]struct {
		body []byte
		h    http.Header
		now  time.Time
	}{
		"tampered body":   {append([]byte(nil), bytes.Replace(whBody, []byte("e1"), []byte("e2"), 1)...), whHeaders(good, ts), whNow},
		"wrong secret":    {whBody, whHeaders("v1,"+sign(bytes.Repeat([]byte{9}, 32), "evt_1", ts, whBody), ts), whNow},
		"old timestamp":   {whBody, whHeaders("v1,"+sign(whKey, "evt_1", ts-301, whBody), ts-301), whNow},
		"future":          {whBody, whHeaders("v1,"+sign(whKey, "evt_1", ts+301, whBody), ts+301), whNow},
		"wrong version":   {whBody, whHeaders("v2,"+sign(whKey, "evt_1", ts, whBody), ts), whNow},
		"no signature":    {whBody, whHeaders("", ts), whNow},
		"bad timestamp":   {whBody, whHeaders(good, ts), whNow},
		"other id signed": {whBody, whHeaders("v1,"+sign(whKey, "evt_2", ts, whBody), ts), whNow},
	}
	cases["bad timestamp"].h.Set("webhook-timestamp", "abc")
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := VerifyWebhook(c.body, c.h, whSecret, at(c.now)); !errors.Is(err, ErrWebhookSignature) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestVerifyWebhookMultipleSignatures(t *testing.T) {
	ts := whNow.Unix()
	// While a secret rotates, deliveries carry one signature per secret.
	h := whHeaders("v1,"+sign(bytes.Repeat([]byte{9}, 32), "evt_1", ts, whBody)+" v1,"+sign(whKey, "evt_1", ts, whBody), ts)
	if _, err := VerifyWebhook(whBody, h, whSecret, at(whNow)); err != nil {
		t.Fatal(err)
	}
	// And a receiver can accept either of two secrets.
	h = whHeaders("v1,"+sign(whKey, "evt_1", ts, whBody), ts)
	if _, err := VerifyWebhook(whBody, h, whOther+" "+whSecret, at(whNow)); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyWebhookRampsendSignatureHeader(t *testing.T) {
	ts := whNow.Unix()
	sig := sign(whKey, "evt_1", ts, whBody)
	h := http.Header{}
	h.Set("webhook-id", "evt_1")
	h.Set("Rampsend-Signature", fmt.Sprintf("t=%d,v1=bogus,v1=%s", ts, sig))
	if _, err := VerifyWebhook(whBody, h, whSecret, at(whNow)); err != nil {
		t.Fatal(err)
	}
	h.Set("webhook-timestamp", strconv.FormatInt(ts+1, 10))
	if _, err := VerifyWebhook(whBody, h, whSecret, at(whNow)); err == nil {
		t.Fatal("mismatched timestamps accepted")
	}
}

func TestVerifyWebhookTolerance(t *testing.T) {
	ts := whNow.Unix() - 600
	h := whHeaders("v1,"+sign(whKey, "evt_1", ts, whBody), ts)
	if _, err := VerifyWebhook(whBody, h, whSecret, at(whNow)); err == nil {
		t.Fatal("10-minute-old delivery accepted by default")
	}
	if _, err := VerifyWebhook(whBody, h, whSecret, at(whNow), WithWebhookTolerance(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyWebhookBadSecret(t *testing.T) {
	ts := whNow.Unix()
	h := whHeaders("v1,"+sign(whKey, "evt_1", ts, whBody), ts)
	for _, s := range []string{"", "whsec_", "whsec_!!!", "whsec_" + base64.StdEncoding.EncodeToString([]byte("short"))} {
		_, err := VerifyWebhook(whBody, h, s, at(whNow))
		var ve *WebhookVerificationError
		if !errors.As(err, &ve) || !strings.Contains(ve.Reason, "secret") || (s != "" && s != "whsec_" && strings.Contains(err.Error(), s)) {
			t.Fatalf("secret %q: err = %v", s, err)
		}
	}
}

func TestWebhookHandler(t *testing.T) {
	var got *WebhookEvent
	h := WebhookHandler(whSecret, func(_ context.Context, ev *WebhookEvent) error { got = ev; return nil })
	ts := time.Now().Unix()
	req := httptest.NewRequest("POST", "/hooks", bytes.NewReader(whBody))
	for k, v := range whHeaders("v1,"+sign(whKey, "evt_1", ts, whBody), ts) {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 204 || got == nil || got.Type != "email.delivered" {
		t.Fatalf("code=%d ev=%v", rec.Code, got)
	}

	req = httptest.NewRequest("POST", "/hooks", bytes.NewReader(whBody))
	req.Header.Set("webhook-id", "evt_1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 || strings.Contains(rec.Body.String(), "signature") {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}

	big := bytes.Repeat([]byte("a"), MaxWebhookBody+10)
	req = httptest.NewRequest("POST", "/hooks", bytes.NewReader(big))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("oversized body: %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/hooks", nil))
	if rec.Code != 405 {
		t.Fatalf("GET: %d", rec.Code)
	}

	failing := WebhookHandler(whSecret, func(context.Context, *WebhookEvent) error { return errors.New("db down") })
	req = httptest.NewRequest("POST", "/hooks", bytes.NewReader(whBody))
	for k, v := range whHeaders("v1,"+sign(whKey, "evt_1", ts, whBody), ts) {
		req.Header[k] = v
	}
	rec = httptest.NewRecorder()
	failing.ServeHTTP(rec, req)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "db down") {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
}

// The Standard Webhooks reference vector (standard-webhooks spec test vector, also
// used by the other Rampsend SDKs' tests).
const (
	vecSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	vecID     = "msg_p5jXN8AQM9LWM0D4loKWxJek"
	vecTS     = 1614265330
	vecBody   = `{"test": 2432232314}`
	vecSig    = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
)

func vecHeaders(sig string) http.Header {
	// A hand-built map with lower-case keys, as some frameworks hand them over.
	return http.Header{"webhook-id": {vecID}, "webhook-timestamp": {strconv.Itoa(vecTS)}, "webhook-signature": {sig}}
}

func TestVerifyWebhookReferenceVector(t *testing.T) {
	ev, err := VerifyWebhook([]byte(vecBody), vecHeaders(vecSig), vecSecret, at(time.Unix(vecTS, 0)))
	if err != nil {
		t.Fatal(err)
	}
	if ev.ID != vecID || string(ev.Raw) != vecBody {
		t.Fatalf("event = %+v", ev)
	}
	// On the client too, and among other signatures.
	c := NewClient(testKey)
	if _, err := c.Webhooks.Verify([]byte(vecBody), vecHeaders("v1,Zm9v v2,abc "+vecSig), vecSecret, at(time.Unix(vecTS+10, 0))); err != nil {
		t.Fatal(err)
	}
	// Tolerance in both directions (300 s).
	for _, d := range []int64{-301, 301} {
		_, err := VerifyWebhook([]byte(vecBody), vecHeaders(vecSig), vecSecret, at(time.Unix(vecTS+d, 0)))
		var ve *WebhookVerificationError
		if !errors.As(err, &ve) || ve.Reason != "timestamp outside the tolerance" {
			t.Fatalf("now %+d: err = %v", d, err)
		}
	}
	for _, d := range []int64{-300, 300} {
		if _, err := VerifyWebhook([]byte(vecBody), vecHeaders(vecSig), vecSecret, at(time.Unix(vecTS+d, 0))); err != nil {
			t.Fatalf("now %+d: %v", d, err)
		}
	}
}

func TestVerifyWebhookReasons(t *testing.T) {
	now := at(time.Unix(vecTS, 0))
	cases := map[string]struct {
		h    http.Header
		body string
	}{
		"missing webhook-id or webhook-timestamp header": {http.Header{"webhook-signature": {vecSig}}, vecBody},
		"no v1 signature":       {vecHeaders("v2,abc"), vecBody},
		"no matching signature": {vecHeaders(vecSig), `{"test": 1}`},
	}
	for want, c := range cases {
		_, err := VerifyWebhook([]byte(c.body), c.h, vecSecret, now)
		var ve *WebhookVerificationError
		if !errors.As(err, &ve) || ve.Reason != want || !errors.Is(err, ErrWebhookSignature) {
			t.Fatalf("%s: err = %v", want, err)
		}
		if strings.Contains(err.Error(), "MfKQ9r8") {
			t.Fatal("secret in error")
		}
	}
}
