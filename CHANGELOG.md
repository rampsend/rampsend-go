# Changelog

All notable changes to the Go SDK. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the SDK uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.1.0]

### Added

- Every operation of the Rampsend API (generated from API version 2026-12-07), as typed services on `rampsend.Client`.
- Narrow, jittered retries; automatic idempotency keys; `ListAll` iterators; `*rampsend.Error` with kinds and helpers.
- Webhook verification (`VerifyWebhook`, `client.Webhooks.Verify`, `WebhookHandler`).
- Full API coverage (308 operations), CSV downloads returned as strings, long-poll timeouts, and `TwoStep[T]` results for two-step operations.
