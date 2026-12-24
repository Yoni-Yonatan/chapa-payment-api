# chapa-payment-api

A small backend API for **Chapa API v2** (test mode), written in Go using the
standard library only (no frameworks, no SDKs, no database drivers).

Endpoints this project will expose:

- `POST /payments/initialize` — create a payment and get a Chapa checkout URL
- `GET /payments/{reference}` — read the local status of a payment
- `POST /webhooks/chapa` — receive Chapa webhook notifications

## Quick start

```bash
cp .env.example .env   # then fill in your test keys
go run .
go test ./...
```

> Full setup, run, tunnel and testing instructions are added on the
> `feat/readme` branch.
