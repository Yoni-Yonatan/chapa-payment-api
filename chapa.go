package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// chapaBaseURL is the Chapa API v2 base URL (from docs.chapa.global).
const chapaBaseURL = "https://api.chapa.global/v2"

// ChapaClient talks to Chapa. It uses a plain http.Client WITH a timeout,
// so a slow or unreachable Chapa server can never hang our own server.
type ChapaClient struct {
	secretKey string
	baseURL   string
	http      *http.Client
}

// NewChapaClient builds a client that authenticates with your test secret key.
func NewChapaClient(secretKey string) *ChapaClient {
	return &ChapaClient{
		secretKey: secretKey,
		baseURL:   chapaBaseURL,
		http:      &http.Client{Timeout: 15 * time.Second},
	}
}

// Customer is the "customer" object of POST /v2/payments/hosted.
type Customer struct {
	FirstName   string `json:"first_name,omitempty"`
	LastName    string `json:"last_name,omitempty"`
	Email       string `json:"email,omitempty"`
	PhoneNumber string `json:"phone_number,omitempty"`
}

// HostedCheckoutRequest is the body of POST /v2/payments/hosted.
// Amounts are INTEGER CENTS; minimum 100.
type HostedCheckoutRequest struct {
	Amount            int64          `json:"amount"`
	Currency          string         `json:"currency"`
	MerchantReference string         `json:"merchant_reference,omitempty"` // max 20 chars
	Customer          *Customer      `json:"customer,omitempty"`
	CallbackURL       string         `json:"callback_url,omitempty"`
	ReturnURL         string         `json:"return_url,omitempty"`
	Meta              map[string]any `json:"meta,omitempty"`
}

// checkoutResult is the part of the initialize response we care about.
type checkoutResult struct {
	CheckoutURL string `json:"checkout_url"`
	CreatedAt   string `json:"created_at"`
	ExpiresAt   string `json:"expires_at"`
}

// verifyResult is the part of GET /v2/payments/{reference}/verify we care about.
//
// All money fields are INTEGER CENTS. Watch out: Chapa can add its service fee
// ON TOP of the amount requested, so Amount may be larger than what we asked
// for and ServiceFee is what makes up the difference. Use amountMatches to
// compare against our own record rather than comparing Amount directly.
type verifyResult struct {
	Status            string `json:"status"` // SUCCESS, PENDING, FAILED, CANCELLED...
	Amount            int64  `json:"amount"` // integer cents, possibly including ServiceFee
	ServiceFee        int64  `json:"service_fee"`
	Currency          string `json:"currency"`
	MerchantReference string `json:"merchant_reference"`
	ChapaReference    string `json:"chapa_reference"`
	PaymentMethod     string `json:"payment_method"`
}

// amountMatches reports whether the amount Chapa reports is the amount we asked
// for.
//
// Chapa can charge its service fee on top, so a payment we recorded as 100
// cents can come back as amount=103, service_fee=3. Two shapes are accepted and
// nothing else:
//
//	amount == recorded                  - no fee added
//	amount - service_fee == recorded    - fee added on top
//
// Anything else is a genuine mismatch and must be rejected, so a wrong,
// doubled or partial amount can never mark a payment as settled. Note the fee
// is only ever allowed to EXPLAIN the difference: when service_fee is 0 (or
// absent) this is exactly an equality check.
//
// A NEGATIVE service fee is rejected outright, before either comparison. It is
// not something Chapa can legitimately send, and allowing it would let a fee of
// -3 turn a 97 payment into a "match" for 100 - the one way this arithmetic
// could be talked into accepting less money than we asked for.
func amountMatches(recorded int64, verified verifyResult) bool {
	if verified.ServiceFee < 0 {
		return false
	}
	if verified.Amount == recorded {
		return true
	}
	return verified.Amount-verified.ServiceFee == recorded
}

// logVerification records what Chapa reported for one payment.
//
// Deliberately limited to our own reference, the money fields and the payment
// method: no secret keys and no customer name, email or phone number, so this
// is safe to leave switched on in production.
func logVerification(reference string, v *verifyResult) {
	log.Printf("chapa verify: reference=%s status=%s amount=%d service_fee=%d net=%d currency=%s payment_method=%q",
		reference, v.Status, v.Amount, v.ServiceFee, v.Amount-v.ServiceFee, v.Currency, v.PaymentMethod)
}

// apiEnvelope is the shared Chapa response shape: {status, message, data, error}.
type apiEnvelope struct {
	Status  string          `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
	Error   *apiError       `json:"error"`
}

type apiError struct {
	Code    string `json:"code"`
	Details any    `json:"details"`
}

// Initialize creates a hosted checkout and returns the checkout URL.
// idempotencyKey must be unique for a new payment and reused when retrying
// that same payment (Chapa replays the first response for the same key).
func (c *ChapaClient) Initialize(ctx context.Context, req HostedCheckoutRequest, idempotencyKey string) (*checkoutResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/payments/hosted", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.secretKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Idempotency-Key", idempotencyKey)

	var out checkoutResult
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Verify asks Chapa for the CURRENT state of a payment. The path accepts
// either our merchant reference or Chapa's reference.
func (c *ChapaClient) Verify(ctx context.Context, reference string) (*verifyResult, error) {
	endpoint := c.baseURL + "/payments/" + url.PathEscape(reference) + "/verify"

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.secretKey)

	var out verifyResult
	if err := c.do(httpReq, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// do sends the request, checks the HTTP status and the top-level "status"
// field, then decodes the "data" object into out.
func (c *ChapaClient) do(req *http.Request, out any) error {
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("chapa request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read chapa response: %w", err)
	}

	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("chapa returned HTTP %d with an unreadable body", resp.StatusCode)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return fmt.Errorf("chapa error (HTTP %d): %s", resp.StatusCode, msg)
	}

	// Top-level status describes the API OPERATION, not the payment.
	// Anything other than "success" means the call itself did not work.
	if env.Status != "" && env.Status != "success" {
		return fmt.Errorf("chapa returned status %q: %s", env.Status, env.Message)
	}

	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode chapa data: %w", err)
		}
	}
	return nil
}
