package rampsend

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrorKind is an error's category. The values are the error class names every
// Rampsend SDK uses (sdks/CONVENTIONS.md §4), so logs read the same across languages.
type ErrorKind string

const (
	KindAuthentication ErrorKind = "AuthenticationError" // 401
	KindPermission     ErrorKind = "PermissionError"     // 403
	KindNotFound       ErrorKind = "NotFoundError"       // 404
	KindConflict       ErrorKind = "ConflictError"       // 409 (incl. confirm_required)
	KindValidation     ErrorKind = "ValidationError"     // 400, 413, 415, 422
	KindRateLimit      ErrorKind = "RateLimitError"      // 429 (short-term limits and quotas)
	KindServer         ErrorKind = "ServerError"         // 5xx
	KindConnection     ErrorKind = "ConnectionError"     // no answer: network failure
	KindTimeout        ErrorKind = "TimeoutError"        // no answer in time
	KindOther          ErrorKind = "RampsendError"       // anything else (e.g. 402, a redirect, an unreadable answer)
)

// Client-side error codes (Error.Code when the API's own code isn't available).
const (
	CodeNetworkError       = "network_error"
	CodeTimeout            = "timeout"
	CodeInvalidResponse    = "invalid_response"
	CodeUnexpectedRedirect = "unexpected_redirect"
	CodePayloadTooLarge    = "payload_too_large"
)

// Quota and policy codes: a limit that waiting a few seconds won't lift. Never retried.
var quotaCodes = map[string]bool{
	"daily_limit_reached":             true,
	"plan_limit_reached":              true,
	"trial_limit_reached":             true,
	"agent_subscribe_limit":           true,
	"scheduled_limit_reached":         true,
	"scheduled_storage_limit_reached": true,
	"upload_limit_reached":            true,
	"fetch_limit_reached":             true,
	"allowance_exhausted":             true,
	"insufficient_credits":            true,
}

// FieldError points at one invalid field of the request.
type FieldError struct {
	Pointer string `json:"pointer"` // RFC 6901 JSON pointer as a URI fragment, e.g. "#/to/1"
	Detail  string `json:"detail"`
	Code    string `json:"code,omitempty"`
}

// Error is every failure a call returns: an error answer from the API (RFC 9457
// problem details) or a client-side failure (StatusCode 0, Code network_error /
// timeout, or invalid_response for an answer that couldn't be read). It never
// contains the API key.
type Error struct {
	StatusCode int           // 0 when no answer arrived
	Code       string        // the API's stable code, e.g. "validation_error", or a client-side Code* constant
	Message    string        // a human sentence
	RequestID  string        // quote it when you contact support
	Errors     []FieldError  // which fields were refused, when the API says
	RetryAfter time.Duration // from the Retry-After header, when sent

	// Set when Code is "confirm_required": the action waits for a person's yes.
	// Show Summary to them and, only after they agree, repeat the same request with
	// confirm_token in its params. The SDK never confirms on its own.
	ConfirmToken string
	Summary      json.RawMessage

	// Body is the raw problem document, when one came back.
	Body json.RawMessage

	// Err is the underlying cause of a client-side failure (a net error,
	// context.DeadlineExceeded, a JSON error ...).
	Err error
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("rampsend: ")
	if e.StatusCode != 0 {
		fmt.Fprintf(&b, "%d ", e.StatusCode)
	}
	b.WriteString(e.Code)
	if e.Message != "" {
		b.WriteString(": " + e.Message)
	}
	if e.RequestID != "" {
		b.WriteString(" (request " + e.RequestID + ")")
	}
	return b.String()
}

// Unwrap returns the cause of a client-side failure.
func (e *Error) Unwrap() error { return e.Err }

// Timeout reports whether no answer arrived in time (net.Error style).
func (e *Error) Timeout() bool { return e.Code == CodeTimeout }

// Kind returns the error's category.
func (e *Error) Kind() ErrorKind {
	switch e.Code {
	case CodeTimeout:
		return KindTimeout
	case CodeNetworkError:
		return KindConnection
	}
	switch s := e.StatusCode; {
	case s == 0 && e.Code == CodePayloadTooLarge:
		return KindValidation
	case s == 401:
		return KindAuthentication
	case s == 403:
		return KindPermission
	case s == 404:
		return KindNotFound
	case s == 409:
		return KindConflict
	case s == 400 || s == 413 || s == 415 || s == 422:
		return KindValidation
	case s == 429:
		return KindRateLimit
	case s >= 500:
		return KindServer
	}
	return KindOther
}

func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

func kindOf(err error) ErrorKind {
	if e := asError(err); e != nil {
		return e.Kind()
	}
	return ""
}

// IsAuthentication reports whether the API key was refused (401).
func IsAuthentication(err error) bool { return kindOf(err) == KindAuthentication }

// IsPermission reports whether the key lacks a scope, role or plan for this call (403).
func IsPermission(err error) bool { return kindOf(err) == KindPermission }

// IsNotFound reports whether err is a 404 answer.
func IsNotFound(err error) bool { return kindOf(err) == KindNotFound }

// IsConflict reports whether err is a 409 answer.
func IsConflict(err error) bool { return kindOf(err) == KindConflict }

// IsValidation reports whether the request itself was refused as invalid.
func IsValidation(err error) bool { return kindOf(err) == KindValidation }

// IsRateLimited reports whether err is a 429 answer. IsQuotaExceeded tells the
// limits that waiting won't lift apart from short-term rate limits.
func IsRateLimited(err error) bool { return kindOf(err) == KindRateLimit }

// IsServer reports whether the API failed on its side (5xx).
func IsServer(err error) bool { return kindOf(err) == KindServer }

// IsConnection reports whether no answer arrived (network failure or timeout).
func IsConnection(err error) bool {
	k := kindOf(err)
	return k == KindConnection || k == KindTimeout
}

// IsTimeout reports whether no answer arrived in time.
func IsTimeout(err error) bool { return kindOf(err) == KindTimeout }

// IsQuotaExceeded reports whether err is a daily, plan, trial or credit limit.
// Retrying won't help; the SDK never retries these.
func IsQuotaExceeded(err error) bool {
	e := asError(err)
	return e != nil && quotaCodes[e.Code]
}

// IsConfirmationRequired reports whether the action waits for a person's
// confirmation (Error.ConfirmToken holds the token).
func IsConfirmationRequired(err error) bool {
	e := asError(err)
	return e != nil && e.Code == "confirm_required"
}

// scrub drops a URL's query from transport error text (it never holds the key,
// but keeps errors short and free of request data).
func scrub(s string) string {
	if i := strings.IndexByte(s, '?'); i >= 0 {
		if j := strings.IndexAny(s[i:], "\": "); j >= 0 {
			return s[:i] + s[i+j:]
		}
		return s[:i]
	}
	return s
}

func clientError(code, msg string, cause error) *Error {
	return &Error{Code: code, Message: msg, Err: cause}
}

type problemDoc struct {
	Title        string          `json:"title"`
	Detail       string          `json:"detail"`
	Instance     string          `json:"instance"`
	Code         string          `json:"code"`
	Error        json.RawMessage `json:"error"`
	Errors       json.RawMessage `json:"errors"`
	ConfirmToken string          `json:"confirm_token"`
	Summary      json.RawMessage `json:"summary"`
}

func decodeError(status int, body []byte, requestID string, retryAfter time.Duration) *Error {
	e := &Error{StatusCode: status, RequestID: requestID, RetryAfter: retryAfter}
	if len(body) > 0 && json.Valid(body) {
		e.Body = append(json.RawMessage(nil), body...)
		var p problemDoc
		if json.Unmarshal(body, &p) == nil {
			e.Code = p.Code
			e.ConfirmToken, e.Summary = p.ConfirmToken, p.Summary
			var legacy string
			_ = json.Unmarshal(p.Error, &legacy)
			for _, m := range []string{legacy, p.Detail, p.Title} {
				if m != "" {
					e.Message = m
					break
				}
			}
			if len(p.Errors) > 0 {
				_ = json.Unmarshal(p.Errors, &e.Errors) // a shape we don't know is left out, never fatal
			}
			if e.RequestID == "" {
				e.RequestID = p.Instance
			}
		}
	}
	if e.Code == "" {
		switch {
		case status >= 300 && status < 400:
			e.Code = CodeUnexpectedRedirect
		case status >= 500:
			e.Code = "internal_error"
		default:
			e.Code = fmt.Sprintf("http_%d", status)
		}
	}
	if e.Message == "" {
		if status >= 300 && status < 400 {
			e.Message = "the API answered with a redirect, which the SDK never follows"
		} else {
			e.Message = fmt.Sprintf("the API answered %d %s", status, httpStatusText(status))
		}
	}
	return e
}
