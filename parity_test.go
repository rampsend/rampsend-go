package rampsend

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTextResponse(t *testing.T) {
	var accept string
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		if strings.HasSuffix(r.URL.Path, "/missing/results.csv") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"code":"not_found","detail":"No such import."}`))
			return
		}
		w.Header().Set("Content-Type", "text/csv")
		_, _ = w.Write([]byte("email,status\nada@example.com,ok\n"))
	}))
	got, err := c.Imports.GetResultsCSV(context.Background(), "imp_1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "email,status\nada@example.com,ok\n" {
		t.Fatalf("got %q", got)
	}
	if !strings.HasPrefix(accept, "text/csv") {
		t.Fatalf("accept %q", accept)
	}
	_, err = c.Imports.GetResultsCSV(context.Background(), "missing")
	if !IsNotFound(err) {
		t.Fatalf("want not found, got %v", err)
	}
}

func TestLongPollTimeout(t *testing.T) {
	lp := &longPoll{param: "timeout", def: 25, max: 50}
	cases := map[string]time.Duration{"": 40 * time.Second, "5": 20 * time.Second, "500": 65 * time.Second, "-3": 15 * time.Second, "x": 40 * time.Second}
	for v, want := range cases {
		q := map[string][]string{}
		if v != "" {
			q["timeout"] = []string{v}
		}
		if got := lp.timeout(q); got != want {
			t.Errorf("timeout=%q: got %v want %v", v, got, want)
		}
	}
}

func TestLongPollStretchesAndCallerWins(t *testing.T) {
	// The server answers after 150 ms. A 100 ms client timeout fails a normal call, but a long
	// poll stretches past it (wait 0 s + 15 s); a per-call WithTimeout still wins.
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		writeJSON(w, 200, `{"messages":[]}`, nil)
	}), WithTimeout(100*time.Millisecond), WithMaxRetries(0))
	ctx := context.Background()
	if _, err := c.Inboxes.WaitForMessages(ctx, "in_1", &InboxesWaitForMessagesParams{Timeout: Int(0)}); err != nil {
		t.Fatalf("long poll should outlast the client timeout: %v", err)
	}
	_, err := c.Inboxes.WaitForMessages(ctx, "in_1", &InboxesWaitForMessagesParams{Timeout: Int(0)}, WithTimeout(50*time.Millisecond))
	if !IsTimeout(err) {
		t.Fatalf("caller timeout should win, got %v", err)
	}
	if _, err := c.Inboxes.List(ctx); !IsTimeout(err) {
		t.Fatalf("ordinary call should time out, got %v", err)
	}
}

func TestTwoStepConfirmation(t *testing.T) {
	calls := 0
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			writeJSON(w, 202, `{"action_required":"confirm","summary":["Send to 1,204 people"],"confirm_token":"ct_123","expires_at":"2026-12-18T17:00:00Z","confirmed":false,"preview":{"subject":"Hi"}}`, nil)
			return
		}
		writeJSON(w, 200, `{"id":"c1","status":"sending","recipients":1204}`, nil)
	}))
	ctx := context.Background()
	first, err := c.Campaigns.Send(ctx, "c1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !first.NeedsConfirmation() || first.Result != nil || first.Confirmation.ConfirmToken != "ct_123" || first.Confirmation.Summary[0] != "Send to 1,204 people" || first.StatusCode != 202 {
		t.Fatalf("bad confirmation: %+v", first)
	}
	if calls != 1 {
		t.Fatalf("the SDK must not confirm by itself: %d calls", calls)
	}
	tok := first.Confirmation.ConfirmToken
	second, err := c.Campaigns.Send(ctx, "c1", &CampaignSendRequest{ConfirmToken: &tok})
	if err != nil {
		t.Fatal(err)
	}
	if second.NeedsConfirmation() || second.Result == nil || second.Result.Status != "sending" {
		t.Fatalf("bad result: %+v", second)
	}
}

func TestTwoStepAcceptedWithoutTokenIsResult(t *testing.T) {
	c, _ := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 202, `{"id":"m1","status":"running"}`, nil)
	}))
	res, err := c.Migrations.Start(context.Background(), "m1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.NeedsConfirmation() || res.Result == nil {
		t.Fatalf("202 without a token is the result: %+v", res)
	}
}

func writeJSON(w http.ResponseWriter, status int, body string, h http.Header) {
	for k, vs := range h {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
