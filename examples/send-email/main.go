// Sends one email. Run with RAMPSEND_API_KEY set:
//
//	go run ./examples/send-email ada@example.com
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	rampsend "github.com/rampsend/rampsend-go"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: send-email <to>")
	}
	client := rampsend.NewClient("") // reads RAMPSEND_API_KEY
	if err := client.Err(); err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sent, err := client.Emails.Send(ctx, &rampsend.SendEmailRequest{
		From:    "Acme <hello@acme.example>",
		To:      os.Args[1],
		Subject: "Hello from Go",
		HTML:    rampsend.String("<p>It works.</p>"),
		Text:    rampsend.String("It works."),
	})
	if err != nil {
		var e *rampsend.Error
		if errors.As(err, &e) {
			log.Fatalf("refused: %s: %s (request %s)", e.Code, e.Message, e.RequestID)
		}
		log.Fatal(err)
	}
	if sent.ID != nil {
		log.Println("queued", *sent.ID)
	}
}
