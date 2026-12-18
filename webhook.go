package rampsend

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DefaultWebhookTolerance is how far a delivery's timestamp may be from now.
const DefaultWebhookTolerance = 5 * time.Minute

// MaxWebhookBody is the largest body WebhookHandler reads.
const MaxWebhookBody = 1 << 20

// ErrWebhookSignature matches (errors.Is) every verification failure.
var ErrWebhookSignature = errors.New("rampsend: webhook verification failed")

// WebhookVerificationError means a delivery could not be verified. Reason is a
// short phrase for your logs (it never holds the secret); answer the sender the
// same way whatever the reason.
type WebhookVerificationError struct{ Reason string }

func (e *WebhookVerificationError) Error() string {
	return "rampsend: webhook verification failed: " + e.Reason
}

// Is makes errors.Is(err, ErrWebhookSignature) true.
func (e *WebhookVerificationError) Is(target error) bool { return target == ErrWebhookSignature }

func verifyFail(reason string) error { return &WebhookVerificationError{Reason: reason} }

// WebhookEvent is one verified webhook delivery.
type WebhookEvent struct {
	ID          string          `json:"id"` // event id, stable across retries: use it to drop duplicates
	Type        string          `json:"type"`
	CreatedAt   string          `json:"created_at"`
	APIVersion  string          `json:"api_version"`
	WorkspaceID string          `json:"workspace_id"`
	Test        bool            `json:"test"`
	Data        json.RawMessage `json:"data"`
	Timestamp   time.Time       `json:"-"` // when this attempt was signed
	Raw         json.RawMessage `json:"-"` // the whole body
}

// WebhookOption tunes VerifyWebhook.
type WebhookOption func(*webhookOptions)

type webhookOptions struct {
	tolerance time.Duration
	now       func() time.Time
}

// WithWebhookTolerance changes the allowed clock difference (default 5 minutes, at most 1 hour).
func WithWebhookTolerance(d time.Duration) WebhookOption {
	return func(o *webhookOptions) {
		if d > 0 && d <= time.Hour {
			o.tolerance = d
		}
	}
}

// withWebhookNow is for tests.
func withWebhookNow(f func() time.Time) WebhookOption {
	return func(o *webhookOptions) { o.now = f }
}

// Verify checks a webhook delivery locally (no request is made); it is
// VerifyWebhook on the client, for symmetry with the other SDKs.
func (s *WebhooksService) Verify(payload []byte, headers http.Header, secret string, opts ...WebhookOption) (*WebhookEvent, error) {
	return VerifyWebhook(payload, headers, secret, opts...)
}

// VerifyWebhook checks a delivery's signature and timestamp and returns the event.
// Pass the raw request body exactly as received (before any JSON decoding), the
// request headers, and the endpoint's signing secret (whsec_...). Several
// secrets can be given while you rotate: pass them space-separated.
func VerifyWebhook(payload []byte, headers http.Header, secret string, opts ...WebhookOption) (*WebhookEvent, error) {
	o := webhookOptions{tolerance: DefaultWebhookTolerance, now: time.Now}
	for _, f := range opts {
		if f != nil {
			f(&o)
		}
	}
	keys, err := webhookKeys(secret)
	if err != nil {
		return nil, err
	}

	id := hget(headers, "webhook-id")
	tsRaw := hget(headers, "webhook-timestamp")
	var sigs []string
	if sh := hget(headers, "webhook-signature"); sh != "" {
		for _, part := range strings.Fields(sh) {
			v, sig, ok := strings.Cut(part, ",")
			if ok && v == "v1" && sig != "" {
				sigs = append(sigs, sig)
			}
		}
	}
	if rs := hget(headers, "Rampsend-Signature"); rs != "" {
		t := ""
		var rsigs []string
		for _, part := range strings.Split(rs, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			switch k {
			case "t":
				t = v
			case "v1":
				if v != "" {
					rsigs = append(rsigs, v)
				}
			}
		}
		if tsRaw == "" {
			tsRaw = t
		} else if t != "" && t != tsRaw {
			return nil, verifyFail("the two signature headers disagree")
		}
		sigs = append(sigs, rsigs...)
	}
	if id == "" || tsRaw == "" {
		return nil, verifyFail("missing webhook-id or webhook-timestamp header")
	}
	if len(sigs) == 0 {
		return nil, verifyFail("no v1 signature")
	}
	if len(id) > 256 || len(sigs) > 16 {
		return nil, verifyFail("malformed headers")
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return nil, verifyFail("invalid timestamp")
	}
	diff := o.now().Unix() - ts
	if diff < 0 {
		diff = -diff
	}
	if time.Duration(diff)*time.Second > o.tolerance {
		return nil, verifyFail("timestamp outside the tolerance")
	}

	signed := make([]byte, 0, len(id)+len(tsRaw)+len(payload)+2)
	signed = append(signed, id...)
	signed = append(signed, '.')
	signed = append(signed, tsRaw...)
	signed = append(signed, '.')
	signed = append(signed, payload...)

	ok := false
	for _, k := range keys {
		m := hmac.New(sha256.New, k)
		m.Write(signed)
		want := []byte(base64.StdEncoding.EncodeToString(m.Sum(nil)))
		for _, s := range sigs {
			if hmac.Equal([]byte(s), want) {
				ok = true
			}
		}
	}
	if !ok {
		return nil, verifyFail("no matching signature")
	}

	ev := &WebhookEvent{Timestamp: time.Unix(ts, 0).UTC(), Raw: append(json.RawMessage(nil), payload...)}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil || fields == nil {
		return nil, verifyFail("the body is not a JSON object")
	}
	// Field by field, so a field of an unexpected shape never fails a verified delivery.
	_ = json.Unmarshal(fields["id"], &ev.ID)
	_ = json.Unmarshal(fields["type"], &ev.Type)
	_ = json.Unmarshal(fields["created_at"], &ev.CreatedAt)
	_ = json.Unmarshal(fields["api_version"], &ev.APIVersion)
	_ = json.Unmarshal(fields["workspace_id"], &ev.WorkspaceID)
	_ = json.Unmarshal(fields["test"], &ev.Test)
	ev.Data = fields["data"]
	if ev.ID == "" {
		ev.ID = id
	}
	return ev, nil
}

func webhookKeys(secret string) ([][]byte, error) {
	var keys [][]byte
	for _, s := range strings.Fields(secret) {
		s = strings.TrimPrefix(s, "whsec_")
		k, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(k) < 16 {
			return nil, verifyFail("invalid signing secret")
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, verifyFail("missing signing secret")
	}
	return keys, nil
}

// WebhookHandler returns an http.Handler that verifies each delivery and calls
// handle with it. Failed verification answers 400 without detail; an error from
// handle answers 500 so the delivery is retried. Only POST is accepted and at
// most 1 MB of body is read.
func WebhookHandler(secret string, handle func(context.Context, *WebhookEvent) error, opts ...WebhookOption) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxWebhookBody+1))
		if err != nil || len(body) > MaxWebhookBody {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ev, err := VerifyWebhook(body, r.Header, secret, opts...)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := handle(r.Context(), ev); err != nil {
			http.Error(w, "error", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// hget reads a header whatever the case of the map key (http.Header built by hand
// may hold non-canonical keys).
func hget(h http.Header, name string) string {
	if v := h.Get(name); v != "" {
		return v
	}
	for k, vs := range h {
		if len(vs) > 0 && strings.EqualFold(k, name) {
			return vs[0]
		}
	}
	return ""
}
