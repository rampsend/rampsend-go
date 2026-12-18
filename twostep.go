package rampsend

import (
	"bytes"
	"encoding/json"
	"net/http"
)

// Confirmation is the API asking a person to agree before a big change (send a campaign,
// delete a profile, publish an automation…). Nothing has changed yet. Show Summary to the
// person; only after they agree, repeat the same call with ConfirmToken in its params.
// The SDK never confirms on its own.
type Confirmation struct {
	ActionRequired string           `json:"action_required,omitempty"`
	Summary        []string         `json:"summary,omitempty"`
	Counts         map[string]int64 `json:"counts,omitempty"`
	Warnings       []string         `json:"warnings,omitempty"`
	ConfirmToken   string           `json:"confirm_token"`
	ExpiresAt      string           `json:"expires_at,omitempty"`
	// Preview holds extra detail some actions add (a campaign send shows what goes out).
	Preview json.RawMessage `json:"preview,omitempty"`
}

// TwoStep is the result of a two-step operation. Exactly one of Result and Confirmation
// is set: Confirmation when the API answered 202 with a confirm_token (nothing changed),
// Result otherwise. Raw keeps the answer as it came.
type TwoStep[T any] struct {
	Result       *T
	Confirmation *Confirmation
	StatusCode   int
	Raw          json.RawMessage
}

// NeedsConfirmation reports whether the call only returned a confirmation request.
func (t *TwoStep[T]) NeedsConfirmation() bool { return t != nil && t.Confirmation != nil }

func (t *TwoStep[T]) decodeSuccess(status int, body []byte) error {
	t.StatusCode = status
	t.Raw = append(json.RawMessage(nil), bytes.TrimSpace(body)...)
	if status == http.StatusAccepted {
		var probe struct {
			ConfirmToken string `json:"confirm_token"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			return err
		}
		if probe.ConfirmToken != "" {
			var c Confirmation
			if err := json.Unmarshal(body, &c); err != nil {
				return err
			}
			t.Confirmation = &c
			return nil
		}
	}
	var r T
	if err := json.Unmarshal(body, &r); err != nil {
		return err
	}
	t.Result = &r
	return nil
}
