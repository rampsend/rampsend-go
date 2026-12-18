package rampsend_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"

	rampsend "github.com/rampsend/rampsend-go"
)

func Example() {
	client := rampsend.NewClient(os.Getenv("RAMPSEND_API_KEY"))

	sent, err := client.Emails.Send(context.Background(), &rampsend.SendEmailRequest{
		From:    "Acme <hello@acme.example>",
		To:      "ada@example.com",
		Subject: "Your order has shipped",
		HTML:    rampsend.String("<p>It's on the way.</p>"),
	})
	if err != nil {
		var apiErr *rampsend.Error
		if errors.As(err, &apiErr) {
			log.Printf("refused: %s (%s)", apiErr.Code, apiErr.RequestID)
		}
		return
	}
	fmt.Println(sent)
}

func ExampleEmailsService_ListAll() {
	client := rampsend.NewClient("")
	for email, err := range client.Emails.ListAll(context.Background(), &rampsend.EmailsListParams{
		Status: rampsend.String("bounced"),
	}).All() {
		if err != nil {
			log.Print(err)
			break
		}
		fmt.Println(email.ID)
	}
}

func ExampleWebhookHandler() {
	secret := os.Getenv("RAMPSEND_WEBHOOK_SECRET")
	http.Handle("/webhooks/rampsend", rampsend.WebhookHandler(secret, func(ctx context.Context, ev *rampsend.WebhookEvent) error {
		switch ev.Type {
		case "email.bounced":
			// ev.Data holds the event's fields as JSON.
		}
		return nil
	}))
}

func ExampleIsConfirmationRequired() {
	client := rampsend.NewClient("")
	_, err := client.Threads.Reply(context.Background(), "thread-id", &rampsend.ThreadsReplyRequest{})
	if rampsend.IsConfirmationRequired(err) {
		var apiErr *rampsend.Error
		errors.As(err, &apiErr)
		// Show apiErr.Summary to the person. Only after they agree, send the same
		// request again with apiErr.ConfirmToken in the body.
	}
}
