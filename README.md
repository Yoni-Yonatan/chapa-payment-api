# chapa-payment-api

A small backend API for **Chapa API v2** (test mode), written in Go using the
**standard library only** — no frameworks, no third-party packages, no database
drivers, no Chapa SDK.

Endpoints:

| Method | Path                     | What it does                                            |
| ------ | ------------------------ | ------------------------------------------------------- |
| POST   | `/payments/initialize`   | Create a payment, get a Chapa `checkout_url`            |
| GET    | `/payments/{reference}`  | Read the local status of a payment (`404` if unknown)   |
| POST   | `/webhooks/chapa`        | Receive and authenticate Chapa webhook notifications    |
| GET    | `/health`                | Simple liveness check                                   |

## How the payment flow works

1. Your app calls `POST /payments/initialize`. We validate the input, create a
   unique reference with `crypto/rand`, save the payment as `pending`, and call
   Chapa `POST /v2/payments/hosted` with the header
   `Idempotency-Key: <reference>` (v2 requires it), and we return the
   `checkout_url` and the `reference`.
2. You redirect the customer to `checkout_url` to pay on Chapa's page.
3. Chapa calls `POST /webhooks/chapa`. We check the HMAC-SHA256 signature on the
   **raw body**, then call Chapa `GET /v2/payments/{reference}/verify` and check
   that `status`, `amount` and `currency` match our record before marking the
   payment `paid` — exactly once, even if duplicates arrive together.

## Requirements

- Go **1.22 or newer** (`go version`)
- A Chapa merchant account with **test** keys
- Optional: a tunnel such as `cloudflared` so Chapa can reach your local server

## Setup

```bash
cp .env.example .env
```

Then open `.env` and fill in your values (**never commit this file**):

```
PORT=3000
CHAPA_SECRET_KEY=CHAPA_TEST_...
CHAPA_WEBHOOK_SECRET=some-long-random-string
```

- `CHAPA_SECRET_KEY` — Dashboard → **Settings → API Keys** (test mode **private**
  key). API **v2** test keys start with `CHAPA_TEST_...` and live keys with
  `CHAPA_LIVE_...`. Old **v1** keys such as `CHASECK_TEST-...` do **not** work —
  Chapa replies `401 UNAUTHORIZED`.
- `CHAPA_WEBHOOK_SECRET` — any random string **you** invent. Paste the same value
  in the Chapa dashboard (Settings → Webhooks) so Chapa signs requests with it.
  Generate one with: `openssl rand -hex 32`.

## Run

```bash
go run .
```

The server listens on `http://localhost:3000` (or your `PORT`).

> Tip (Windows): use `127.0.0.1` instead of `localhost` in `curl` if
> `localhost` does not connect.

## Test

```bash
go test ./...       # runs the webhook tests (signature, duplicates, verify)
go vet ./...
gofmt -l .          # prints nothing = formatting is clean
```

## Expose your server to Chapa (tunnel)

Chapa needs a public HTTPS URL to call your webhook. In a second terminal:

```bash
cloudflared tunnel --url http://localhost:3000
```

Copy the `https://....trycloudflare.com` URL it prints. Your webhook endpoint is:

```
https://<your-tunnel>/webhooks/chapa
```

## Set the webhook URL

In the Chapa dashboard: **Settings → Webhooks**, then

- Webhook URL: `https://<your-tunnel>/webhooks/chapa`
- Secret: the same string as `CHAPA_WEBHOOK_SECRET` in your `.env`

## Manual tests

### 1. Payment (initialize)

```bash
curl -s -X POST http://127.0.0.1:3000/payments/initialize \
  -H "Content-Type: application/json" \
  -d '{
    "amount": 10000,
    "currency": "ETB",
    "email": "abebe.kebede@example.com",
    "first_name": "Abebe",
    "last_name": "Kebede",
    "phone_number": "251911000000"
  }'
```

Expected: `201` with `{"reference":"ref_...","checkout_url":"https://checkout.chapa.global/...","status":"pending"}`.
Open the `checkout_url` in a browser and pay with a test method.

### 2. Status

```bash
curl -s http://127.0.0.1:3000/payments/ref_xxxxxxxxxxxx
```

Expected: the stored payment JSON. An unknown reference returns `404`.

### 3. Webhook — valid signature

```bash
SECRET="the-same-value-as-CHAPA_WEBHOOK_SECRET"
REF="ref_xxxxxxxxxxxx"          # a reference you created above
BODY='{"webhook_type":"payment","event":"payment.success","status":"success","mode":"test","amount":"10000","currency":"ETB","merchant_reference":"'"$REF"'","chapa_reference":"CH123ABC"}'

SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | sed 's/^.*= //')

curl -i -X POST http://127.0.0.1:3000/webhooks/chapa \
  -H "Content-Type: application/json" \
  -H "x-chapa-signature: $SIG" \
  --data-raw "$BODY"
```

Expected: `200` with `{"changed":true,"status":"ok"}` (the payment is now `paid`).

### 4. Webhook — bad signature

```bash
curl -i -X POST http://127.0.0.1:3000/webhooks/chapa \
  -H "Content-Type: application/json" \
  -H "x-chapa-signature: deadbeef" \
  --data-raw '{"webhook_type":"payment","event":"payment.success"}'
```

Expected: **`401`** `{"error":"invalid signature"}`.

### 5. Webhook — duplicate

Run the **valid signature** command from step 3 a second time.

Expected: still `200`, but `{"changed":false,"status":"ok"}` — the payment stays
`paid` and nothing changes twice.

## Security notes

- Keys live only in `.env`, which is listed in `.gitignore`. Never print or
  commit secrets.
- The webhook signature is checked over the **raw** request body **before**
  parsing, using `hmac.Equal` (constant-time comparison).
- The payments file is written atomically (temp file, then `rename`) so it is
  never left half-written.
- `Store` uses a `sync.Mutex` so two webhooks arriving at the same moment cannot
  both flip a payment to `paid`.

## Verify a payment manually

    curl.exe -X POST http://localhost:3000/payments/YOUR_REFERENCE/verify

This project uses Chapa API v2 in test mode.