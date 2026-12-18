// Verifies webhook deliveries by hand, for routers that don't take an
// http.Handler. Run with RAMPSEND_WEBHOOK_SECRET set (whsec_...):
//
//	go run ./examples/webhook-verify
package main

import (
	"io"
	"log"
	"net/http"
	"os"

	rampsend "github.com/rampsend/rampsend-go"
)

func main() {
	secret := os.Getenv("RAMPSEND_WEBHOOK_SECRET")
	http.HandleFunc("POST /webhooks/rampsend", func(w http.ResponseWriter, r *http.Request) {
		// The raw body, exactly as received: verify before decoding anything.
		body, err := io.ReadAll(io.LimitReader(r.Body, rampsend.MaxWebhookBody))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		ev, err := rampsend.VerifyWebhook(body, r.Header, secret)
		if err != nil {
			log.Print(err) // a short reason, never the secret
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		log.Printf("event %s: %s", ev.ID, ev.Type)
		w.WriteHeader(http.StatusNoContent)
	})
	log.Fatal(http.ListenAndServe("127.0.0.1:8080", nil))
}
