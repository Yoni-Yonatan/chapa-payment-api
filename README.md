# chapa-payment-api

A small backend API for **Chapa API v2** (test mode), written in Go. It uses the
standard library for everything except talking to PostgreSQL (`pgx` is the only
third-party dependency — no frameworks, no Chapa SDK). Payments and payouts are
stored in **PostgreSQL** (see [Database](#database)).

Endpoints:

| Method | Path                             | What it does                                           |
| ------ | -------------------------------- | ------------------------------------------------------ |
| POST   | `/payments/initialize`           | Create a payment, get a Chapa `checkout_url`           |
| GET    | `/payments/{reference}`          | Read the local status of a payment (`404` if unknown)  |
| POST   | `/payments/{reference}/verify`   | Ask Chapa for the real status and update our record    |
| GET    | `/charges/methods`               | Wallets enabled for a direct charge (`?all=1` for all) |
| POST   | `/charges`                       | Direct charge: collect a payment in our own UI         |
| POST   | `/charges/{reference}/authorize` | Poll a USSD charge, or submit the customer's OTP       |
| GET    | `/banks`                         | Payout destinations straight from Chapa (`?country=ET`)|
| GET    | `/balance`                       | Chapa balance in cents (`?currency=ETB`)               |
| POST   | `/payouts`                       | Send money out of our Chapa balance                    |
| GET    | `/payouts/{reference}`           | Read the local status of a payout (`404` if unknown)   |
| POST   | `/payouts/{reference}/verify`    | Ask Chapa for the real payout state                    |
| POST   | `/payouts/bulk`                  | Send several payouts in one request — **currently `503`, see below** |
| POST   | `/webhooks/chapa`                | Receive and authenticate Chapa webhook notifications   |
| GET    | `/health`                        | Simple liveness check (no token needed)                |

Every route **except** `POST /webhooks/chapa` and `GET /health` requires a bearer
token, so the API is not open to anyone who can reach the port:

```
Authorization: Bearer <LOCAL_API_TOKEN>
```

`POST /webhooks/chapa` is authenticated by its **HMAC signature** instead, because
Chapa does not know our token.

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

## How a payout works (money out)

1. `GET /banks` lists the destinations Chapa currently allows. The `bank_slug`
   always comes from that list — it is **never** hard-coded here, because a
   wrong slug would send money to the wrong place.
2. `POST /payouts` validates the input, checks the amount against the bank's own
   limits, our `MAX_PAYOUT_CENTS` cap **and** the available balance, saves the
   payout as `pending`, then calls Chapa `POST /v2/payouts` with
   `Idempotency-Key: <reference>`.
3. A success from Chapa only means the request was **accepted**. The record stays
   `pending`. `POST /payouts/{reference}/verify`, or the `payout.success` /
   `payout.failed` webhook, is what moves it to `paid` / `failed`.
4. If Chapa **refuses** the request (4xx), it answered "no" and the payout cannot
   exist, so the record goes straight to `failed` with Chapa's own text in
   `failure_reason`. If the answer never arrived (timeout, connection error) or
   Chapa failed on its side (5xx), the record stays `pending`: the payout might
   exist, and only verify can settle that. Either way the reference is spent, so a
   retry always needs a **new** one.
5. Payout amounts must match **exactly**. Chapa charges the payout fee
   separately instead of adding it on top, unlike a payment — so there is no
   service-fee allowance to make here. A mismatch never becomes `paid`; if Chapa
   also reports the payout as failed/cancelled, the row closes as `failed` with
   both amounts in `failure_reason` (see
   [Bulk payouts are switched off](#bulk-payouts-are-switched-off)).

## How a direct charge works (our own UI)

1. `GET /charges/methods` lists the wallets enabled for direct charge on this
   account.
2. `POST /charges` creates a **new** `ch_…` reference for the attempt, saves it
   as `pending`, and calls Chapa `POST /v2/payments/direct`. The reply's
   `auth_type` says what the customer must do next.
3. `POST /charges/{reference}/authorize` calls Chapa's validate endpoint: it
   polls a USSD charge, or submits the customer's OTP. Either way we then call
   Chapa `GET /v2/payments/{reference}/verify` before recording anything, so the
   customer is only given value once Chapa confirms it server-side.
4. Every attempt is its own record with its own reference, so a retry is a new
   attempt rather than a replay.

## Requirements

- Go **1.22 or newer** (`go version`)
- **PostgreSQL** installed locally (the data lives there — there is no Docker
  setup and no JSON-file fallback)
- A Chapa merchant account with **test** keys
- Optional: a tunnel such as `cloudflared` so Chapa can reach your local server

## Setup

```bash
cp .env.example .env
```

Then open `.env` and fill in your values (**never commit this file**):

```
HOST=127.0.0.1
PORT=3000
LOCAL_API_TOKEN=some-long-random-string
MAX_PAYOUT_CENTS=100000
CHAPA_SECRET_KEY=CHAPA_TEST_...
CHAPA_WEBHOOK_SECRET=some-long-random-string
DATABASE_URL=postgres://USER:PASSWORD@127.0.0.1:5432/chapa_payments?sslmode=disable
TEST_DATABASE_URL=postgres://USER:PASSWORD@127.0.0.1:5432/chapa_payments_test?sslmode=disable
```

- `HOST` / `PORT` — where the server listens. `HOST` defaults to `127.0.0.1`
  (this machine only). Set `HOST=0.0.0.0` only if you really mean to expose it.
- `LOCAL_API_TOKEN` — a random string **you** invent. Every route except the
  webhook and `/health` needs it as `Authorization: Bearer <value>`. The server
  **refuses to start** if it is empty. Generate one with `openssl rand -hex 32`.
- `MAX_PAYOUT_CENTS` — hard ceiling for one payout **and** for the total of a
  bulk batch, in integer cents (`100000` = 1000.00 ETB). Defaults to `100000`.
- `BULK_PAYOUTS_ENABLED` — `POST /payouts/bulk` is **off** unless this is
  `1`/`true`/`yes`/`on`; any other value is a startup error. Leave it off: Chapa's
  bulk endpoint was measured creating a batch at 100× the amount we sent (see
  [Bulk payouts are switched off](#bulk-payouts-are-switched-off)).
- `CHAPA_SECRET_KEY` — Dashboard → **Settings → API Keys** (test mode **private**
  key). API **v2** test keys start with `CHAPA_TEST_...` and live keys with
  `CHAPA_LIVE_...`. Old **v1** keys such as `CHASECK_TEST-...` do **not** work —
  Chapa replies `401 UNAUTHORIZED`.
- `CHAPA_WEBHOOK_SECRET` — any random string **you** invent. Paste the same value
  in the Chapa dashboard (Settings → Webhooks) so Chapa signs requests with it.
  The server **refuses to start** if it is empty, because an empty secret makes
  every signature forgeable. Generate one with: `openssl rand -hex 32`.
- `DATABASE_URL` — where payments and payouts are stored. The server **refuses to
  start** if it is empty or is not a `postgres://` / `postgresql://` URL, and it
  stops with a clear message if the database cannot be reached. The password is
  never logged — only `host:port/database`.
- `TEST_DATABASE_URL` — a **separate** database used by `go test`. It is emptied
  between tests, so it must not be the same database as `DATABASE_URL`; the
  tests refuse to run if the two point at the same host, port and database name.
  When it is not set at all, the PostgreSQL tests are skipped.

## Database

Payments and payouts are stored in PostgreSQL. The schema is created and updated
automatically at startup by the migrations embedded in the binary, so a fresh
database needs no manual SQL. Create the two databases once:

```bash
createdb chapa_payments
createdb chapa_payments_test
```

The tables are:

| Table      | Keyed by    | Notes                                                        |
| ---------- | ----------- | ------------------------------------------------------------ |
| `payments` | `reference` | `amount` is `bigint` **cents**; `status` is `pending`/`paid`/`failed` |
| `payouts`  | `reference` | the reference doubles as the Chapa `Idempotency-Key`; a failed payout also carries `failure_reason` |

Rules the database enforces itself, so they cannot be bypassed by a bug in the
Go code or by two servers running at once:

- `reference` is the PRIMARY KEY → a duplicate is rejected with a unique
  violation; the API turns that into `409`.
- `CHECK (amount > 0)`, `CHECK (status IN ('pending','paid','failed'))`,
  `CHECK (currency <> '')` and `CHECK (char_length(reference) <= 20)` (Chapa's
  `merchant_reference` limit).
- Status changes run in a transaction with `SELECT … FOR UPDATE`, and the "`paid`
  is final" rule is applied there: a late failure event can never un-pay a
  payment, and `changed` is `true` for exactly one caller even when several
  webhooks arrive together.
- A bulk payout batch is ONE multi-row `INSERT` inside one transaction, so it
  either saves every line or none.
- `failure_reason` is `NOT NULL DEFAULT ''`: a failed payout always has a
  readable explanation, and no code ever has to handle a NULL.

Money is stored as `bigint` **cents** — never a floating-point number.

Migrations live in `migrations/` and are embedded in the binary. `0001` creates
the tables; `0002` adds `payouts.failure_reason`.

## Run

```bash
go run .            # applies any pending migrations, then serves
```

The server listens on `http://127.0.0.1:3000` (or your `HOST`/`PORT`). If
`LOCAL_API_TOKEN`, `CHAPA_WEBHOOK_SECRET` or `DATABASE_URL` is empty, or the
database cannot be reached, it prints `refusing to start: ...` and exits instead
of running insecurely.

Two maintenance commands, run from the same binary (so they share the exact same
schema and record type as the server):

```bash
go run . -migrate                     # apply migrations and exit
go run . -import-json payments.json   # import an old JSON file and exit
```

`-import-json` reads the file **read-only** — it never changes or deletes it —
inserts what is missing (`ON CONFLICT DO NOTHING`) and prints how many rows it
imported and how many it skipped, so it is safe to run twice.

> Tip (Windows): use `127.0.0.1` instead of `localhost` in `curl` if
> `localhost` does not connect.

## Test

```bash
go test ./...       # handler tests + PostgreSQL tests (skipped without TEST_DATABASE_URL)
go test -count=1 ./...
go vet ./...
gofmt -l .          # prints nothing = formatting is clean
```

The handler tests use an in-memory test double and need no database. The
PostgreSQL tests (`pg_store_test.go`) run against `TEST_DATABASE_URL` and cover
the things only a real database can prove: a duplicate reference is rejected,
`paid` stays final, two concurrent webhooks change a record once, a bad line
rolls the whole batch back, and bad amounts/statuses are refused by the schema.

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

Every command below **except the two webhook examples** needs your token. Set it
once in your shell:

```bash
TOKEN="the-same-value-as-LOCAL_API_TOKEN"
```

Without it the API answers `401 {"error":"missing or invalid API token"}`.

### 1. Payment (initialize)

```bash
curl -s -X POST http://127.0.0.1:3000/payments/initialize \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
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
curl -s http://127.0.0.1:3000/payments/ref_xxxxxxxxxxxx \
  -H "Authorization: Bearer $TOKEN"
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

### 6. Direct charge

Ask which wallets can be charged directly:

```bash
curl -s http://127.0.0.1:3000/charges/methods \
  -H "Authorization: Bearer $TOKEN"
```

Start a charge. `?type=` may also be sent in the body; the URL wins. Leave
`reference` out and the server creates a new `ch_…` one for the attempt:

```bash
curl -s -X POST "http://127.0.0.1:3000/charges?type=telebirr" \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "amount": 1000,
    "currency": "ETB",
    "mobile": "0911223344",
    "first_name": "Abebe",
    "last_name": "Kebede",
    "email": "abebe.kebede@example.com"
  }'
```

Expected: `201` with `{"reference":"ch_...","chapa_reference":"...","status":"pending","auth_type":"USSD|OTP","next":"..."}`.
The record is `pending` — starting a charge is not the same as being paid.

Then authorize it (add `"otp":"..."` only when `auth_type` is an OTP type):

```bash
curl -s -X POST http://127.0.0.1:3000/charges/ch_xxxxxxxxxxxx/authorize \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
  -d '{}'
```

Expected: `200` with the payment JSON. We call Chapa's validate endpoint and
then `GET /v2/payments/{reference}/verify`; only a `SUCCESS` there makes it
`paid`. Until then it stays `pending`.

### 7. Payouts

Check the balance and the destinations first:

```bash
curl -s "http://127.0.0.1:3000/balance?currency=ETB" \
  -H "Authorization: Bearer $TOKEN"
curl -s "http://127.0.0.1:3000/banks?country=ET" \
  -H "Authorization: Bearer $TOKEN"
```

Copy a `bank_slug` from that list — do not guess one. Then send the payout:

```bash
curl -s -X POST http://127.0.0.1:3000/payouts \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "amount": 1000,
    "currency": "ETB",
    "account_name": "Abebe Bikila",
    "account_number": "1000123456789",
    "bank_slug": "cbe_bank",
    "reference": "po_demo_1"
  }'
```

Expected: `201`. The status is **`pending`** even though Chapa accepted it, and
re-sending the same `reference` returns `409` instead of paying twice.

Settle it with Chapa:

```bash
curl -s -X POST http://127.0.0.1:3000/payouts/po_demo_1/verify \
  -H "Authorization: Bearer $TOKEN"
```

Expected: `200` with `"status":"paid"` or `"status":"failed"`, and `"changed"`
telling you whether anything moved. Run it twice — the second call reports
`"changed":false`. If Chapa has no payout for the reference at all (nothing was ever
created), this call is what closes the row as `failed` — see
[Closing a payout Chapa has no record of](#closing-a-payout-chapa-has-no-record-of).

Several at once (all-or-nothing) — **this answers `503` until bulk is switched
back on**, see [Bulk payouts are switched off](#bulk-payouts-are-switched-off).
The call below is what it will look like then, kept here so the shape is not lost:

```bash
curl -s -X POST http://127.0.0.1:3000/payouts/bulk \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
  -d '{
    "title": "December payouts",
    "currency": "ETB",
    "payouts": [
      {"amount": 1000, "account_name": "Abebe Bikila", "account_number": "1000123456789", "bank_slug": "cbe_bank",  "reference": "po_demo_b1"},
      {"amount": 2000, "account_name": "Sara Tesfaye", "account_number": "1000987654321", "bank_slug": "telebirr", "reference": "po_demo_b2"}
    ]
  }'
```

Expected today: `503` with an error that says bulk payouts are disabled and to use
`POST /payouts` once per line. Nothing is saved and Chapa is not called.

`title` above is **our** label for the batch only: Chapa API v2 has no `title` field,
so it is never forwarded. We send Chapa `items` with a top-level `currency` and a
nested `account` object per item — the v2 shape, not the older flat/`bulk_data` one.

A payout webhook looks like this (note the `account` block and `webhook_type`):

```bash
SECRET="the-same-value-as-CHAPA_WEBHOOK_SECRET"
BODY='{"webhook_type":"payout","event":"payout.success","status":"success","mode":"test","amount":"1000","currency":"ETB","merchant_reference":"po_demo_1","chapa_reference":"CH123ABC","payout_type":"customer_payout","account":{"account_name":"Abebe Bikila","account_number":"1000123456789","bank_slug":"cbe_bank"}}'

SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | sed 's/^.*= //')

curl -i -X POST http://127.0.0.1:3000/webhooks/chapa \
  -H "Content-Type: application/json" \
  -H "x-chapa-signature: $SIG" \
  --data-raw "$BODY"
```

Expected: `200` with `{"changed":true,"payout_status":"paid","status":"ok"}`.

## Run sheet: looking at the stored data

The old run sheet used `cat payouts.json` / `cat payments.json`. Those files are
gone — the data is in PostgreSQL now — so read it with `psql` instead. Open a
session on the same database as `DATABASE_URL`:

```bash
# Windows (Git Bash); psql is not on PATH after a normal install:
PSQL="/c/Program Files/PostgreSQL/18/bin/psql.exe"
# macOS / Linux:
PSQL=psql

"$PSQL" "postgres://USER:PASSWORD@127.0.0.1:5432/chapa_payments?sslmode=disable"
```

Inside `psql`, `\x on` switches to one field per line (easier to read a whole
record), and `\q` quits. Then:

```sql
-- What is in there, at a glance?
SELECT status, count(*), sum(amount) AS total_cents
FROM payments GROUP BY status ORDER BY status;

SELECT status, count(*), sum(amount) AS total_cents
FROM payouts GROUP BY status ORDER BY status;

-- The ten newest payments (amount is in CENTS: divide by 100 for ETB).
SELECT reference, chapa_reference, amount, amount / 100.0 AS etb,
       currency, status, created_at
FROM payments
ORDER BY created_at DESC
LIMIT 10;

-- One payment, every field.
SELECT * FROM payments WHERE reference = 'ref_xxxxxxxxxxxx';

-- The ten newest payouts.
SELECT reference, chapa_reference, amount, currency, status,
       bank_slug, bank_name, chapa_status, created_at
FROM payouts
ORDER BY created_at DESC
LIMIT 10;

-- Why did anything fail? Chapa's own words are stored on the row.
SELECT reference, chapa_status, failure_reason, updated_at
FROM payouts
WHERE status = 'failed'
ORDER BY updated_at DESC;

-- Still waiting? These are the ones verify has to settle.
SELECT reference, amount, created_at, now() - created_at AS age
FROM payouts
WHERE status = 'pending'
ORDER BY created_at;

-- One payout, every field.
SELECT * FROM payouts WHERE reference = 'po_demo_1';

-- Payouts still waiting to settle - these are the ones verify/time will move.
SELECT reference, amount, chapa_status, created_at
FROM payouts
WHERE status = 'pending'
ORDER BY created_at;

-- Searching from Chapa's side, e.g. a customer disputes CH-... in the dashboard:
SELECT * FROM payments WHERE chapa_reference = 'CH123ABC';
SELECT * FROM payouts  WHERE chapa_reference = 'CH123ABC';
```

Useful schema commands:

```sql
\dt                        -- list the tables
\d payments                -- columns, indexes and CHECK constraints
\d payouts
SELECT * FROM schema_migrations;   -- which migrations have been applied
```

Two checks worth running after a demo, because they should both return **zero
rows** — the database refuses to store anything else:

```sql
-- Nothing may be free, or a nonsense status.
SELECT * FROM payments WHERE amount <= 0 OR status NOT IN ('pending','paid','failed');
SELECT * FROM payouts  WHERE amount <= 0 OR status NOT IN ('pending','paid','failed');

-- No reference may repeat or exceed Chapa's 20-character merchant_reference.
SELECT reference FROM payments GROUP BY reference HAVING count(*) > 1;
SELECT reference FROM payouts  GROUP BY reference HAVING count(*) > 1;
```

### If a payout is refused

A payout can fail before any money moves, and the answer tells you which half is
at fault:

| What you see | What it means | What to do |
| ------------ | ------------- | ---------- |
| `400` + `is outside the limits for` / `unknown bank_slug` / `amount must be` | our own validation, before Chapa | fix the request; nothing was saved |
| `409` + `this reference has already been used: <ref>` | that reference is on a payout row already | use a **new** reference; a payout reference is never sent twice |
| `409` + `amount ... is more than the available balance ...` | not enough Chapa test balance | check `GET /balance` |
| `503` + `payouts are not enabled on the Chapa account` | Chapa has the transfers product switched **off** for your business — this is an account setting, not a bad request | enable API transfers in the Chapa dashboard, or ask Chapa support to enable them, then retry with a new reference |
| `502` + `chapa payout failed: …` where Chapa answered **4xx** | Chapa **refused** the payout | the row is already `failed` and carries Chapa's text in `failure_reason`; read it, fix the cause, retry with a **new** reference |
| `502` + `chapa payout failed: chapa request failed: …` (timeout, connection) or a **5xx** | **unknown**: Chapa may have accepted the payout and be sending it | the row is left `pending` on purpose — settle it with `POST /payouts/{reference}/verify` once the create is over |
| `503` + `bulk payouts are temporarily disabled` on `/payouts/bulk` | bulk is switched off after a measured 100× amount on Chapa's side | send the lines one at a time with `POST /payouts`; see [Bulk payouts are switched off](#bulk-payouts-are-switched-off) |

The rule behind the last two rows is the important one. A **4xx** is Chapa
answering "no", so the payout cannot exist: the row is closed as `failed` and
Chapa's own words are stored in `failure_reason` (a `4xx` including the
transfers-disabled one, and for a bulk batch every line of the refused batch). A
timeout, a connection error, a `5xx`, or an answer we could not read proves
nothing — the payout may exist — so the row stays `pending` with an empty
`failure_reason` until verify settles it. Writing "failed" over a payout that
actually left the account would hide money that moved.

Either way the reference is **spent**: posting it again is `409` before Chapa is
called, so a retry can never send the same payout twice. Trying again means a new
reference.

### Closing a payout Chapa has no record of

A payout that stays `pending` forever is usually one that never made it past
creation. Verify is the way to close it, and it needs no SQL:

```bash
curl -s -X POST http://127.0.0.1:3000/payouts/po_run_1/verify -H "Authorization: Bearer $LOCAL_API_TOKEN"
```

If Chapa answers `Payout not found`, the payout was never created, and the row is
recorded as `failed` with `failure_reason = "chapa has no payout with this
reference: chapa error (HTTP 400): Payout not found"`. The reply is the usual
verify body, so `changed: true` means this call is what closed it:

```json
{
  "reference": "po_run_1",
  "amount": 1000,
  "currency": "ETB",
  "status": "failed",
  "failure_reason": "chapa has no payout with this reference: chapa error (HTTP 400): Payout not found",
  "created_at": "…",
  "updated_at": "…",
  "changed": true
}
```

**Is that safe?** It is, and only because of the guards around it:

- the reference is the one the create would have carried, and it is what Chapa
  keys a payout by — a payout we had created would be found by it;
- the row is still `pending`, so no answer ever said it was created;
- the row is **older than two minutes**, so the create request cannot still be in
  flight (our Chapa client times out after 15 seconds). A younger row is answered
  with the usual `502` and left `pending`, because "not found" that soon might
  just be Chapa's index lagging — wait a moment and verify again.

Two caveats worth knowing:

- `paid` is final. A "not found" answer never moves a paid payout, and it returns
  `502` rather than pretending everything is fine.
- Verifying a payout that is **already settled** asks Chapa again, gets the same
  "not found", and answers `502` with `chapa payout verify failed: …` while
  changing nothing. That is the honest answer — Chapa still has no such payout —
  and the row keeps the reason from the call that did settle it.

### Bulk payouts are switched off

`POST /payouts/bulk` answers `503` and does nothing else — no rows, no Chapa call.
That is deliberate, and here is the measurement behind it (test mode, our own API):

| Request | Amount we sent | What Chapa held |
| ------- | -------------- | --------------- |
| `POST /payouts` (`po_run_3`) | `1000` | `1000` cents = **10.00 ETB** — correct |
| `POST /payouts/bulk` (`po_run_b1`, `po_run_b2`, batch `BULK_T__1798458928816`) | `1000` per item | `100000` cents = **1,000.00 ETB** per item — 100× |

The v2 docs say the same unit for both endpoints:

- [Create Payout](https://docs.chapa.global/docs/v2/payouts/payout) — "`amount` number **Integer cents**, minimum `100`" (example `"amount": 10000`).
- [Create Bulk Payout](https://docs.chapa.global/docs/v2/payouts/bulk-payout) — the *Payout Item Object* table says "`amount` number Yes **Integer cents, minimum `100`**" (example `"amount": 5000`).

So our payload is the documented one on both paths, and the two endpoints still
disagree with each other by a factor of 100. Either Chapa's bulk endpoint or its
documentation is wrong, and that is not something this code can decide. Until Chapa
says which, one bulk request is a request to send 100 times the intended money, so
the endpoint is refused rather than "compensated" by dividing amounts here: a
silent `/100` would be a guess, and it would be wrong the moment Chapa fixes the
endpoint.

What is guaranteed while it is off:

- The refusal happens **before** the body is read, so a switched-off server cannot
  save a row, spend a reference, or call Chapa (not even for the bank list or the
  balance).
- `POST /payouts` is unaffected and is the way to send money today: one request per
  line, each with its own reference.
- Turning it back on is one setting, `BULK_PAYOUTS_ENABLED=1`, and only after the
  unit is confirmed in writing. The bulk machinery is still covered by tests
  (`TestPayouts_Bulk_*`), including `TestPayouts_Bulk_SendsAmountsInCents`, which
  pins the number that goes on the wire at integer cents.

The two 100× rows (`po_run_b1`, `po_run_b2`) are **not** settled by this change:
at Chapa they exist at 1,000.00 ETB each, so money may be on its way, and neither row
can be closed as `failed` by us while Chapa still holds a live payout.

An amount that disagrees with the record can never become `paid` — that is the one
status that means money reached the recipient, and both `POST /payouts/{reference}/verify`
and the `payout.*` webhook check it, so a 100× row answers `409` and stays `pending`.
The 409 spells both amounts out in cents and in ETB, says that nothing changed, and
names this defect when the two are exactly 100× apart:

```json
{"error":"amount mismatch: chapa says 100000 cents (1000.00 ETB, service_fee 0 cents), we recorded 1000 cents (10.00 ETB); nothing was changed and the payout stays pending - exactly 100x, the known bulk-payout discrepancy: cancel the batch at Chapa (or ask Chapa to correct the amount), then verify again"}
```

The exception is a payout Chapa itself says is **over** (`failed`, `cancelled`,
`blocked`, `reversed`): that cannot be money delivered at the wrong amount, so it
closes as `failed` with both numbers in `failure_reason` — otherwise such a row could
never leave `pending` at all.

So the way out of the two rows, in order:

1. Cancel the batch `BULK_T__1798458928816` in the Chapa dashboard (or ask Chapa
   support to), which is what stops the money at Chapa's side.
2. Verify each row:

   ```bash
   for ref in po_run_b1 po_run_b2; do
     curl -s -X POST "http://127.0.0.1:3000/payouts/$ref/verify" \
       -H "Authorization: Bearer $TOKEN"; echo
   done
   ```

   With the batch cancelled, each row closes as `failed` and `failure_reason` reads
   something like `chapa reports the payout as CANCELLED and its amount does not match
   what we recorded: chapa says 100000 cents, we recorded 1000 cents - closed as
   failed, never as paid`. Until the batch is cancelled, step 2 keeps answering `409`
   and both rows stay `pending`, which is the honest state: Chapa has them.

## Security notes

- Keys live only in `.env`, which is listed in `.gitignore`. Never print or
  commit secrets. The connection string is never logged either: startup prints
  only `host:port/database`, and database errors are scrubbed of the
  username/password before they are written out.
- The webhook signature is checked over the **raw** request body **before**
  parsing, using `hmac.Equal` (constant-time comparison). An unsigned or wrongly
  signed webhook is rejected with `401` and changes nothing.
- A webhook that says `"mode":"live"` is refused: this server is test-mode only.
- Records are written inside PostgreSQL transactions, so they are never left
  half-written, and the rules that matter are enforced by the database itself:
  `reference` is the PRIMARY KEY, `amount` is a `bigint` of cents with
  `CHECK (amount > 0)`, and `status` is restricted to `pending`/`paid`/`failed`.
- Status changes take a row lock (`SELECT … FOR UPDATE`) inside their own
  transaction, so two webhooks arriving at the same moment cannot both flip a
  record to `paid`. `paid` is final, so a late or out-of-order failure event can
  never un-pay something that already succeeded.
- A payout's `bank_slug` is always validated against Chapa's live bank list, and
  its amount is checked against the available balance, before anything is sent.
- Every API route except the webhook and `/health` requires
  `Authorization: Bearer <LOCAL_API_TOKEN>`, compared in **constant time**
  (`subtle.ConstantTimeCompare`). The server binds `127.0.0.1` by default and
  **refuses to start** if `LOCAL_API_TOKEN` is empty.
- The server also refuses to start if `CHAPA_WEBHOOK_SECRET` or `DATABASE_URL`
  is empty, and the signature check independently rejects every request when the
  secret is empty (an HMAC with an empty key is forgeable by anyone).
- `MAX_PAYOUT_CENTS` caps a single payout **and** the total of a bulk batch, on
  top of Chapa's own per-bank limits. A bulk batch is validated in full — every
  line and bank limit, every reference, the total against the cap and the
  balance — **before** any row is written, and the rows go in as one
  transaction, so a rejected batch saves nothing.
- A direct-charge OTP is passed straight through to Chapa and is never stored or
  logged. A payout's account number is masked before it is logged.
