// A net/http server that receives Rampsend webhooks with WebhookHandler and
// sends a welcome email when someone subscribes. Run with RAMPSEND_API_KEY and
// RAMPSEND_WEBHOOK_SECRET set:
//
//	go run ./examples/net-http
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"

	rampsend "github.com/rampsend/rampsend-go"
)

func main() {
	client := rampsend.NewClient("")
	if err := client.Err(); err != nil {
		log.Fatal(err)
	}
	var seen sync.Map // event ids already handled (use your database in production)

	mux := http.NewServeMux()
	mux.Handle("/webhooks/rampsend", rampsend.WebhookHandler(os.Getenv("RAMPSEND_WEBHOOK_SECRET"),
		func(ctx context.Context, ev *rampsend.WebhookEvent) error {
			if _, dup := seen.LoadOrStore(ev.ID, true); dup {
				return nil
			}
			if ev.Type != "contact.subscribed" {
				return nil
			}
			var data struct {
				Email string `json:"email"`
			}
			if err := json.Unmarshal(ev.Data, &data); err != nil || data.Email == "" {
				return nil
			}
			_, err := client.Emails.Send(ctx, &rampsend.SendEmailRequest{
				From:    "Acme <hello@acme.example>",
				To:      data.Email,
				Subject: "Welcome",
				HTML:    rampsend.String("<p>Glad to have you.</p>"),
			}, rampsend.WithIdempotencyKey("welcome-"+ev.ID)) // the same event never sends twice
			return err // an error answers 500, so the delivery comes again
		}))
	log.Fatal(http.ListenAndServe("127.0.0.1:8080", mux))
}
