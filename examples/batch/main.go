// Sends the same receipt to several people in one request. Run with
// RAMPSEND_API_KEY set:
//
//	go run ./examples/batch ada@example.com alan@example.com
package main

import (
	"context"
	"log"
	"os"

	rampsend "github.com/rampsend/rampsend-go"
)

func main() {
	client := rampsend.NewClient("")
	html := "<p>Thanks for your order.</p>"
	var emails []rampsend.BatchEmail
	for _, to := range os.Args[1:] {
		emails = append(emails, rampsend.BatchEmail{From: "Acme <hello@acme.example>", To: to, Subject: "Your receipt", HTML: &html})
	}
	if len(emails) == 0 {
		log.Fatal("usage: batch <to> [<to> ...]")
	}
	// Permissive: valid emails are sent even when others in the batch are refused.
	res, err := client.Emails.Batch.Send(context.Background(), emails,
		rampsend.WithBatchValidation(rampsend.BatchValidationPermissive),
		rampsend.WithIdempotencyKey("receipts-example-1"))
	if err != nil {
		log.Fatal(err)
	}
	for i, r := range res.Data {
		if r != nil && r.ID != nil {
			log.Printf("%d: queued %s", i, *r.ID)
		}
	}
	for _, e := range res.Errors {
		log.Printf("refused %s: %s", e.Pointer, e.Detail)
	}
}
