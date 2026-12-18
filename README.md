# Rampsend Go SDK

The official Go client for the [Rampsend](https://www.rampsend.com) email API: transactional and marketing email, events, profiles, lists, automations, inboxes and webhooks.

- Typed services and structs generated from Rampsend's public API description, with a small hand-written core.
- Standard library only (Go 1.23 or newer), no dependencies.
- Safe by default: HTTPS only, automatic idempotency keys, narrow retries that never work around a limit.

## Install

```sh
go get github.com/rampsend/rampsend-go
```

## Quick start

```go
client := rampsend.NewClient(os.Getenv("RAMPSEND_API_KEY"))

sent, err := client.Emails.Send(ctx, &rampsend.SendEmailRequest{
	From:    "Acme <hello@acme.example>",
	To:      "ada@example.com",
	Subject: "Welcome to Acme",
	HTML:    rampsend.String("<p>Thanks for signing up, Ada.</p>"),
})
if err != nil {
	log.Fatal(err)
}
log.Println("queued", *sent.ID)
```

The sender's domain must be verified in your workspace (`client.Domains.Create(...)`, then add the records it lists).

## Authentication

Create an API key in the app under Developers → API keys. Pass it to `NewClient`, or pass `""` and set `RAMPSEND_API_KEY`. Keys carry scopes (`send`, `read`, `contacts`, …); a call outside them fails with the code `missing_scope`.

Keep keys on your server; never ship them in a mobile or desktop app.

`NewClient` never panics. A missing key or a bad option is reported by `client.Err()` and by every call:

```go
client := rampsend.NewClient("",
	rampsend.WithTimeout(10*time.Second), // per attempt, default 30s
	rampsend.WithMaxRetries(1),           // 0 to 5, default 2
)
if err := client.Err(); err != nil {
	log.Fatal(err)
}
```

The base URL comes from `WithBaseURL`, else `RAMPSEND_BASE_URL`, else `https://app.rampsend.com/api/v1`. Keep one client and share it: it is safe for concurrent use.

## Sending

Every method takes a `context.Context` first, then path ids, then the request body or a `*...Params` struct, then options. Wire field names are the API's own, in snake_case JSON tags; optional fields are pointers (`rampsend.String`, `rampsend.Int`, `rampsend.Bool`, `rampsend.Float`).

```go
// Several emails in one request (up to 100)
res, err := client.Emails.Batch.Send(ctx, []rampsend.BatchEmail{
	{From: "Acme <hello@acme.example>", To: "ada@example.com", Subject: "Your receipt", HTML: &receipt},
	{From: "Acme <hello@acme.example>", To: "alan@example.com", Subject: "Your receipt", HTML: &receipt},
}, rampsend.WithBatchValidation(rampsend.BatchValidationPermissive))

// Later, at a set time, and cancel it again
sent, err := client.Emails.Send(ctx, &rampsend.SendEmailRequest{ /* ... */ ScheduledAt: rampsend.String("2027-01-05T09:00:00+01:00")})
_, err = client.Emails.Cancel(ctx, *sent.ID)

// Attachments: small files inline as base64, big ones through an upload
_, err = client.Emails.Send(ctx, &rampsend.SendEmailRequest{ /* ... */ Attachments: []rampsend.Attachment{
	{Filename: rampsend.String("invoice.pdf"), Content: rampsend.String(pdfBase64)},
}})
```

`To`, `Cc`, `Bcc` and `ReplyTo` take a string or a `[]string`. Request bodies over 4,000,000 bytes fail before anything is sent (code `payload_too_large`).

Calls that create something (sending, batches, events, profiles, enrolments, …) carry an `Idempotency-Key`: the SDK makes a random one per call and reuses it across that call's retries, so a retry never sends twice. Pass your own to make retries across processes safe too:

```go
client.Emails.Send(ctx, req, rampsend.WithIdempotencyKey("order-1042-shipped"))
```

## Errors

Every failure is a `*rampsend.Error`:

| Field | Meaning |
| --- | --- |
| `StatusCode` | HTTP status, 0 when no answer arrived |
| `Code` | The API's stable code (`validation_error`, `daily_limit_reached`, …), or `network_error`, `timeout`, `invalid_response` |
| `Message` | A human sentence |
| `RequestID` | Quote it when you contact us |
| `Errors` | Which fields were refused (JSON pointers), when the API says |
| `RetryAfter` | From the `Retry-After` header |

`err.Kind()` names the category the same way every Rampsend SDK does: `AuthenticationError` (401), `PermissionError` (403), `NotFoundError` (404), `ConflictError` (409), `ValidationError` (400, 413, 415, 422), `RateLimitError` (429), `ServerError` (5xx), `ConnectionError`, `TimeoutError`, else `RampsendError`. Helpers read better in a switch:

```go
_, err := client.Emails.Get(ctx, id)
switch {
case rampsend.IsNotFound(err):
	// no such email
case rampsend.IsQuotaExceeded(err):
	// a daily, plan, trial or credit limit: retrying won't help
case rampsend.IsRateLimited(err):
	// slow down; the SDK already retried what was safe to retry
case err != nil:
	var e *rampsend.Error
	if errors.As(err, &e) {
		log.Printf("%s: %s (request %s)", e.Code, e.Message, e.RequestID)
	}
}
```

## Retries

A failed call is retried at most twice by default (`WithMaxRetries`, 0 to 5, on the client or one call), with exponential backoff and full jitter (0.5 s base, 8 s cap), or as long as `Retry-After` says:

- `rate_limited`, `recipient_rate_limited`, `service_unavailable` and `idempotency_conflict` are retried, but never when `Retry-After` asks for more than 60 seconds (a `Retry-After` the SDK can't read, such as a negative number or text, counts as too long, so the call is not retried);
- other server errors, network failures and timeouts are retried only when repeating the call is safe: `GET`, `PUT`, `DELETE`, or a call that carries an Idempotency-Key;
- quota and policy answers (`daily_limit_reached`, `plan_limit_reached`, `trial_limit_reached`, `allowance_exhausted`, …) and every other 4xx are never retried.

## Pagination

List methods return one page. Paginated lists also have a `ListAll` method that fetches pages as you go (and stops after 10,000 pages):

```go
for email, err := range client.Emails.ListAll(ctx, &rampsend.EmailsListParams{
	Status: rampsend.String("bounced"),
}).All() {
	if err != nil {
		return err
	}
	fmt.Println(email.ID)
}
```

Or use `Next` / `Current` / `Err` on the iterator.

## Webhooks

Verify every delivery before you trust it. `WebhookHandler` accepts POST only, reads at most 1 MB, checks the signature and the timestamp, and calls you with the event:

```go
http.Handle("/webhooks/rampsend", rampsend.WebhookHandler(os.Getenv("RAMPSEND_WEBHOOK_SECRET"),
	func(ctx context.Context, ev *rampsend.WebhookEvent) error {
		if ev.Type == "email.delivered" {
			var data struct{ EmailID string `json:"email_id"` }
			_ = json.Unmarshal(ev.Data, &data)
		}
		return nil // an error answers 500, so the delivery comes again
	}))
```

In another framework, call `client.Webhooks.Verify(rawBody, r.Header, secret)` (or `rampsend.VerifyWebhook`) with the body exactly as received. It checks the signature in constant time, refuses deliveries more than 5 minutes from now in either direction, and returns a `*rampsend.WebhookVerificationError` with a short reason. While you rotate a secret, pass both, space-separated. Use `ev.ID` to ignore a delivery you already handled. See [examples/webhook-verify](examples/webhook-verify).

## Two-step changes

Some changes ask for a person's agreement first, in one of two ways. The SDK never confirms for you, and no helper chains the two calls.

- Big actions (sending or canceling a campaign, deleting a profile or segment, publishing an automation…) return a `*rampsend.TwoStep[T]`. When `NeedsConfirmation()` is true, nothing changed: `Confirmation` holds the `Summary` and `ConfirmToken`. Otherwise `Result` is the change.
- Smaller destructive changes made through connected apps fail with `rampsend.IsConfirmationRequired(err)`; the error carries `Summary` and `ConfirmToken`.

Either way, show the summary to a person and repeat the same call with the confirm_token in its params only after they said yes.

```go
res, err := client.Campaigns.Send(ctx, campaignID, nil)
if err != nil {
	return err
}
if res.NeedsConfirmation() {
	// show res.Confirmation.Summary; after a yes:
	tok := res.Confirmation.ConfirmToken
	res, err = client.Campaigns.Send(ctx, campaignID, &rampsend.CampaignSendRequest{ConfirmToken: &tok})
}
```

## Every resource

[REFERENCE.md](REFERENCE.md) lists every service and method with its HTTP route, generated from the API description: `client.Emails`, `client.Emails.Batch`, `client.Profiles`, `client.Lists`, `client.Segments`, `client.Automations`, `client.Webhooks`, `client.Domains`, `client.Analytics`, `client.Inboxes`, `client.Threads` and more. `rampsend.APIVersion` is the API version the SDK was generated from.

CSV downloads (`client.Imports.GetResultsCSV`, `client.Migrations.GetIssuesCSV`) return the text as a string. `client.Inboxes.WaitForMessages` holds the request open while it waits, so its timeout stretches to the wait asked for + 15 s unless you pass `WithTimeout`.

## Security

- Requests go over HTTPS only. Plain HTTP is accepted only for `localhost`, `127.0.0.1` and `[::1]` (local testing); base URLs with credentials in them are refused.
- Redirects are never followed, so your key is never sent anywhere but the API. `WithHTTPClient` copies your `http.Client` to turn redirects off; its `Transport` is used as it is, so its TLS settings are yours to keep safe.
- `WithResponseHook` sees a copy of the final answer whose `Request` carries `Authorization: Bearer rs_…redacted`, so logging it never writes the key.
- The key never appears in errors, and printing the client (`%v`, `%+v`, `%#v`, JSON) shows it redacted.
- Path ids are escaped, so an id can't change the endpoint; `Authorization`, `Content-Type`, `User-Agent` and the other headers the SDK manages can't be overridden.
- No telemetry: the only identifying header is `User-Agent: rampsend-go/<version>`.

## Differences from the conventions

- Options are one `Option` type: `WithTimeout`, `WithMaxRetries` and `WithHeader` work on the client and on a call; `WithBaseURL` and `WithHTTPClient` only on the client; `WithIdempotencyKey`, `WithBatchValidation` and `WithIfMatch` only on a call. An option in the wrong place is an error, not ignored.
- Error classes are kinds (`err.Kind()`) on one `*rampsend.Error` type, as is usual in Go. Cancellation is through the context.
- Fields that take more than one shape (for example `To`) are `any`; decoding never fails on a new field or enum value.

## Development

The services, types and REFERENCE.md are generated from `sdks/spec/manifest.json`. Don't edit them by hand:

```sh
node sdks/tools/gen-go.mjs          # regenerate
node sdks/tools/gen-go.mjs --check  # fail when out of date
cd sdks/go && gofmt -l . && go vet ./... && go test -race ./...
```

## License

MIT

## About this repository

This repository is a read-only mirror. The Rampsend Go SDK is developed in Rampsend's main
repository and copied here automatically on every change, so the code you see is exactly what
we ship. Generated folders are written from the Rampsend API description (`spec/` when present);
please don't edit them by hand.

- **Bugs and ideas:** open an issue here. We read every one.
- **Pull requests:** welcome as a way to show a fix. We port it into the main repository and
  credit you; the pull request itself is then closed, because the next sync would overwrite it.
- **Security issues:** never open a public issue. See [SECURITY.md](SECURITY.md).
