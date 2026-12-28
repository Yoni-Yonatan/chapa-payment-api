package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// Payout support: sending money from our Chapa balance to a bank account or
// mobile wallet.
//
// The endpoints (from docs.chapa.global, API v2 - the same base URL and the same
// CHAPA_TEST_PRIV_/CHAPA_LIVE_PRIV_ key the rest of this project already uses):
//
//	GET  /v2/payouts/banks?country=ET    - banks and wallets we can pay out to
//	POST /v2/payouts                     - create ONE payout
//	POST /v2/payouts/bulk                - create MANY payouts at once
//	GET  /v2/payouts/{reference}/verify  - current state of one payout
//	GET  /v2/balances?currency=ETB       - available and ledger balance
//
// As everywhere else in this project, every money field is an INTEGER NUMBER OF
// CENTS (20100 = 201.00 ETB).

// PayoutBank is one destination from GET /v2/payouts/banks.
//
// The field to use in a payout is bank_slug ("cbe_bank", "telebirr", ...), NOT a
// bank_code. That is exactly why this list is always fetched from Chapa instead
// of being hard-coded: a stale or guessed slug either fails late or, worse,
// sends real money to the wrong place.
type PayoutBank struct {
	BankName  string `json:"bank_name"`
	BankSlug  string `json:"bank_slug"`
	Type      string `json:"type"` // "bank" or "wallet"
	MinAmount int64  `json:"min_amount"`
	MaxAmount int64  `json:"max_amount"`
	IsActive  bool   `json:"is_active"`
	IsRTGS    bool   `json:"is_rtgs"`
}

// PayoutAccount is the destination account inside a payout response.
type PayoutAccount struct {
	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"`
	BankSlug      string `json:"bank_slug"`
	BankName      string `json:"bank_name,omitempty"`
}

// PayoutAccountRequest is the destination "account" object of POST /v2/payouts
// and of every item of POST /v2/payouts/bulk.
//
// v2 nests the destination under "account": it is NOT a set of flat top-level
// fields. The docs are explicit that either this object - with account_number,
// account_name and bank_slug - or an account_reference is what the endpoint
// requires.
type PayoutAccountRequest struct {
	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"`
	BankSlug      string `json:"bank_slug"`
	BankName      string `json:"bank_name,omitempty"` // optional display name
}

// CreatePayoutRequest is the body of POST /v2/payouts.
//
// MerchantReference is OUR reference. It must be unique: Chapa rejects a reused
// one, and it is the reference we use to look the payout up again later.
type CreatePayoutRequest struct {
	Amount            int64                `json:"amount"` // integer cents, minimum 100
	Currency          string               `json:"currency,omitempty"`
	Account           PayoutAccountRequest `json:"account"`
	MerchantReference string               `json:"merchant_reference,omitempty"` // max 20 chars
	Reason            string               `json:"reason,omitempty"`
}

// BulkPayoutItem is one payout inside POST /v2/payouts/bulk.
//
// The currency normally lives at the TOP LEVEL of a bulk request (see
// bulkPayoutRequest) and is what an item inherits when it omits its own.
type BulkPayoutItem struct {
	Amount            int64                `json:"amount"` // integer cents, minimum 100
	Currency          string               `json:"currency,omitempty"`
	Account           PayoutAccountRequest `json:"account"`
	MerchantReference string               `json:"merchant_reference,omitempty"`
	Reason            string               `json:"reason,omitempty"`
}

// bulkPayoutRequest is the body of POST /v2/payouts/bulk.
//
// The v2 docs are explicit on two points: the array is named "items" (not
// "bulk_data" as the older API used), and "currency" is a TOP-LEVEL field that
// items inherit when they omit their own.
type bulkPayoutRequest struct {
	Items    []BulkPayoutItem `json:"items"`
	Currency string           `json:"currency,omitempty"`
}

// payoutResult is what the payout endpoints return.
//
// Status is UPPERCASE here (SUCCESS, PENDING, FAILED, REVERSED, BLOCKED,
// AUTH_NEEDED, OTP_NEEDED...), exactly like payment verification, which is why
// the same localStatusFromChapa maps it.
//
// For a payout the fee is NOT folded into Amount the way it can be for a
// payment: Amount is the money the recipient gets and ServiceFee is charged
// separately. So Amount must match our record exactly.
type payoutResult struct {
	ChapaReference    string        `json:"chapa_reference"`
	MerchantReference string        `json:"merchant_reference"`
	Amount            int64         `json:"amount"`
	Currency          string        `json:"currency"`
	Status            string        `json:"status"`
	Account           PayoutAccount `json:"account"`
	ServiceFee        int64         `json:"service_fee"`
	Reason            string        `json:"reason"`
	ProcessedAt       string        `json:"processed_at"`
	CreatedAt         string        `json:"created_at"`
	UpdatedAt         string        `json:"updated_at"`
}

// balancesResult is the body of GET /v2/balances. Both maps are
// currency -> integer cents, for example {"ETB": 20100}.
type balancesResult struct {
	AvailableBalance map[string]int64 `json:"available_balance"`
	LedgerBalance    map[string]int64 `json:"ledger_balance"`
}

// postJSON sends a JSON POST and decodes the "data" object into out.
// idempotencyKey is omitted when empty.
func (c *ChapaClient) postJSON(ctx context.Context, path, idempotencyKey string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.secretKey)
	req.Header.Set("Content-Type", "application/json")
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	return c.do(req, out)
}

// getJSON sends a GET and decodes the "data" field into out.
func (c *ChapaClient) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.secretKey)

	return c.do(req, out)
}

// PayoutBanks returns the banks and mobile wallets we can send money to.
// Pass country "" to get every supported country.
func (c *ChapaClient) PayoutBanks(ctx context.Context, country string) ([]PayoutBank, error) {
	path := "/payouts/banks"
	if country != "" {
		path += "?country=" + url.QueryEscape(country)
	}

	var banks []PayoutBank
	if err := c.getJSON(ctx, path, &banks); err != nil {
		return nil, err
	}
	return banks, nil
}

// Balances returns the available and ledger balance for one currency, in cents.
// A currency with no balance at all is reported as 0 rather than an error.
//
// "Available" is the number that matters before a payout: Chapa refuses a
// transfer larger than the available balance.
func (c *ChapaClient) Balances(ctx context.Context, currency string) (available int64, ledger int64, err error) {
	path := "/balances"
	if currency != "" {
		path += "?currency=" + url.QueryEscape(currency)
	}

	var res balancesResult
	if err := c.getJSON(ctx, path, &res); err != nil {
		return 0, 0, err
	}

	key := normalizeCurrency(currency)
	return res.AvailableBalance[key], res.LedgerBalance[key], nil
}

// CreatePayout asks Chapa to send money to one bank account.
//
// IMPORTANT: a successful response only means Chapa ACCEPTED the request.
// Payouts are asynchronous and typically come back PENDING, so this does NOT
// mean the money arrived. Only VerifyPayout or the payout.success webhook can
// establish that. Callers must not release anything on the strength of this
// call alone.
func (c *ChapaClient) CreatePayout(ctx context.Context, req CreatePayoutRequest, idempotencyKey string) (*payoutResult, error) {
	var out payoutResult
	if err := c.postJSON(ctx, "/payouts", idempotencyKey, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// VerifyPayout asks Chapa for the CURRENT state of a payout. Like payment
// verification, the path accepts either our merchant reference or Chapa's.
func (c *ChapaClient) VerifyPayout(ctx context.Context, reference string) (*payoutResult, error) {
	var out payoutResult
	if err := c.getJSON(ctx, "/payouts/"+url.PathEscape(reference)+"/verify", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateBulkPayout sends several payouts in one request.
//
// The v2 response is HTTP 202 with data {chapa_reference, total_payouts,
// status, items, created_at, updated_at}. Each payout in the batch is settled
// independently, so the raw "data" object is handed back as-is for the caller to
// inspect and the individual lines are reconciled with VerifyPayout.
func (c *ChapaClient) CreateBulkPayout(ctx context.Context, currency string, items []BulkPayoutItem, idempotencyKey string) (json.RawMessage, error) {
	body := bulkPayoutRequest{
		Currency: normalizeCurrency(currency),
		Items:    items,
	}

	var out json.RawMessage
	if err := c.postJSON(ctx, "/payouts/bulk", idempotencyKey, body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// logPayoutVerification records what Chapa reported for one payout.
//
// The account NUMBER is masked before it is written: it is a financial
// identifier, and it adds nothing to a log line that the reference does not
// already give us. No keys and no recipient name are logged either.
func logPayoutVerification(reference string, v *payoutResult) {
	log.Printf("chapa payout verify: reference=%s status=%s amount=%d service_fee=%d currency=%s bank_slug=%s account=%s",
		reference, v.Status, v.Amount, v.ServiceFee, v.Currency, v.Account.BankSlug, maskAccountNumber(v.Account.AccountNumber))
}

// maskAccountNumber keeps the last 4 digits and hides the rest, so a log line is
// still useful for support without storing a full account number. Anything with
// 4 or fewer characters is hidden completely.
func maskAccountNumber(number string) string {
	if number == "" {
		return ""
	}
	if len(number) <= 4 {
		return "****"
	}
	return "****" + number[len(number)-4:]
}

// normalizeCurrency upper-cases and trims a currency code, so " etb " and "ETB"
// are treated as the same currency everywhere. It matters for balances because
// Chapa keys its balance maps in upper case.
func normalizeCurrency(currency string) string {
	return strings.ToUpper(strings.TrimSpace(currency))
}
