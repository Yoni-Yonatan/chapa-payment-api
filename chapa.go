package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// errTransfersDisabled is Chapa's answer when the payouts (transfers) product is
// switched OFF for the whole business: HTTP 400 with
//
//	{"status":"error","message":"API transfers are disabled for this business",
//	 "error":{"code":"INVALID_VALUE","details":null}}
//
// It is not a problem with the request we sent, and no amount of retrying or
// reformatting will fix it - somebody has to enable API transfers on the Chapa
// account. It is given its own value so the callers that talk to humans (the
// payout handlers) can say so instead of passing Chapa's wording through, which
// reads like a bad request.
var errTransfersDisabled = errors.New("chapa: API transfers are disabled for this business")

// isTransfersDisabledMessage reports whether a Chapa message is the
// transfers-disabled one. The comparison is deliberately loose about wording: the
// phrase has differed between API versions ("API transfers are disabled for this
// business" in v2, "Transfer API isn't available now, please contact us" in v1)
// and a curly apostrophe must not stop the match.
func isTransfersDisabledMessage(message string) bool {
	m := strings.ToLower(strings.TrimSpace(message))
	m = strings.ReplaceAll(m, "\u2019", "'")

	for _, phrase := range []string{
		"transfers are disabled",
		"transfers is disabled",
		"transfer api isn't available",
		"transfer api is not available",
	} {
		if strings.Contains(m, phrase) {
			return true
		}
	}
	return false
}

// chapaAPIError is a non-2xx answer from Chapa whose body we could read.
//
// The status code is kept as a VALUE, not only formatted into the message, because
// it is what tells a REFUSAL apart from an UNKNOWN:
//
//   - 4xx: Chapa answered and the answer was "no". It will not accept this payout,
//     so the payout cannot exist and the record may be closed as failed;
//   - 5xx: Chapa failed while handling the request. We do not know whether the
//     payout was created, so the record has to stay pending.
//
// Error() reproduces the text callers already saw ("chapa error (HTTP 400): ..."),
// so introducing the type changed no log line and no error body.
type chapaAPIError struct {
	statusCode int
	message    string
}

func (e *chapaAPIError) Error() string {
	return fmt.Sprintf("chapa error (HTTP %d): %s", e.statusCode, e.message)
}

// Unwrap exposes errTransfersDisabled for the one message that has its own
// sentinel, so errors.Is(err, errTransfersDisabled) keeps working without a
// separate return in do().
func (e *chapaAPIError) Unwrap() error {
	if isTransfersDisabledMessage(e.message) {
		return errTransfersDisabled
	}
	return nil
}

// isDefiniteRejection reports whether Chapa REFUSED the request outright, which is
// the only case in which a payout may be recorded as failed.
//
// Only a 4xx counts, and everything else stays "unknown" on purpose:
//
//   - a timeout or a connection error: we never saw an answer at all;
//   - a 5xx: Chapa itself failed while handling the request;
//   - a 2xx whose envelope says "error", or a body we could not read.
//
// In all of those the payout may well have been created, and writing "failed" over
// it would hide money that actually left the account. Those records stay pending
// until POST /payouts/{reference}/verify settles them.
func isDefiniteRejection(err error) bool {
	var apiErr *chapaAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.statusCode >= 400 && apiErr.statusCode < 500
}

// isPayoutNotFound reports Chapa's "there is no payout with this reference" answer
// to verify. It has to be a 4xx that says so: any other rejection (an expired key,
// a malformed reference) tells us nothing about whether the payout exists.
func isPayoutNotFound(err error) bool {
	var apiErr *chapaAPIError
	if !errors.As(err, &apiErr) || !isDefiniteRejection(err) {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.message), "not found")
}

// chapaTimeout bounds every call to Chapa, so a slow or unreachable Chapa server
// can never hang our own server. It is a named constant because the payout
// handlers reason about it: a payout row older than this cannot still have a create
// request in flight.
const chapaTimeout = 15 * time.Second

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
		http:      &http.Client{Timeout: chapaTimeout},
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
		// Returned as a typed error so the CALLER can tell a refusal (4xx) from an
		// unknown (5xx) by the status code instead of parsing this text. The text
		// itself is unchanged, and Unwrap still exposes errTransfersDisabled.
		return &chapaAPIError{statusCode: resp.StatusCode, message: msg}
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
