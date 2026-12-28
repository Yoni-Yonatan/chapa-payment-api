package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// maxBodyBytes caps how big a request body we are willing to read (1 MiB).
const maxBodyBytes = 1 << 20

// application holds the shared pieces every handler needs.
type application struct {
	cfg   Config
	store PaymentStore
	chapa *ChapaClient

	// payouts is a separate store from payments. Money going out is reconciled
	// differently from money coming in (a payout's amount must match exactly),
	// so the two are kept apart rather than mixed into one table's worth of
	// business.
	payouts PayoutStore
}

// loadPayment fetches a payment and writes the HTTP reply itself when that is
// not possible, so handlers stay short:
//
//	payment, ok := a.loadPayment(w, reference, "payment not found")
//	if !ok { return }
//
// Two different failures are deliberately answered differently:
//   - no such reference -> 404 with notFoundMessage, the same message as before;
//   - the lookup itself failed (database down, query error) -> 500, because
//     telling a caller "not found" when we simply could not look would be a lie
//     about a payment that may well exist.
func (a *application) loadPayment(w http.ResponseWriter, reference, notFoundMessage string) (Payment, bool) {
	payment, err := a.store.Get(reference)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, notFoundMessage)
		return Payment{}, false
	}
	if err != nil {
		log.Printf("could not read payment %s: %s", reference, ScrubSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "could not read payment")
		return Payment{}, false
	}
	return payment, true
}

// initializeRequest is the JSON body OUR POST /payments/initialize accepts.
type initializeRequest struct {
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	Email       string `json:"email"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	PhoneNumber string `json:"phone_number"`
	CallbackURL string `json:"callback_url"`
	ReturnURL   string `json:"return_url"`
}

// initializeResponse is what we send back to the caller.
type initializeResponse struct {
	Reference   string `json:"reference"`
	CheckoutURL string `json:"checkout_url"`
	Status      string `json:"status"`
}

// supportedCurrencies matches the currencies listed in the Chapa v2 docs.
var supportedCurrencies = map[string]bool{
	"ETB": true,
	"USD": true,
	"UGX": true,
	"DJF": true,
}

// handleInitialize implements POST /payments/initialize.
//
// Steps:
//  1. decode + validate the input
//  2. create a unique reference with crypto/rand
//  3. save the payment as "pending"
//  4. call Chapa POST /v2/payments/hosted with our test key
//  5. return the checkout_url and the reference
func (a *application) handleInitialize(w http.ResponseWriter, r *http.Request) {
	var req initializeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	reference, err := newReference()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create a reference")
		return
	}

	now := time.Now().UTC()
	payment := &Payment{
		Reference:     reference,
		Amount:        req.Amount,
		Currency:      strings.ToUpper(strings.TrimSpace(req.Currency)),
		Status:        StatusPending,
		CustomerEmail: strings.TrimSpace(req.Email),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := a.store.Create(payment); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save payment")
		return
	}

	checkout, err := a.chapa.Initialize(r.Context(), HostedCheckoutRequest{
		Amount:            payment.Amount,
		Currency:          payment.Currency,
		MerchantReference: payment.Reference,
		Customer: &Customer{
			FirstName:   req.FirstName,
			LastName:    req.LastName,
			Email:       payment.CustomerEmail,
			PhoneNumber: req.PhoneNumber,
		},
		CallbackURL: req.CallbackURL,
		ReturnURL:   req.ReturnURL,
	}, payment.Reference)
	if err != nil {
		// Chapa did not accept the payment. We keep the local record as
		// "pending" and return an error so the caller can try again.
		writeError(w, http.StatusBadGateway, "chapa initialize failed: "+err.Error())
		return
	}

	// The last path segment of the checkout URL is Chapa's payment reference.
	chapaRef := lastPathSegment(checkout.CheckoutURL)
	if err := a.store.SetCheckout(payment.Reference, checkout.CheckoutURL, chapaRef); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save checkout url")
		return
	}

	writeJSON(w, http.StatusCreated, initializeResponse{
		Reference:   payment.Reference,
		CheckoutURL: checkout.CheckoutURL,
		Status:      StatusPending,
	})
}

// handleGetPayment implements GET /payments/{reference}.
// It returns the LOCAL status we stored; it does not call Chapa.
func (a *application) handleGetPayment(w http.ResponseWriter, r *http.Request) {
	reference := r.PathValue("reference")

	payment, ok := a.loadPayment(w, reference, "payment not found")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, payment)
}

// verifyResponse is the body of POST /payments/{reference}/verify: our stored
// record, flattened, plus what Chapa said and whether our copy changed.
type verifyResponse struct {
	Payment
	ChapaStatus string `json:"chapa_status"`
	Changed     bool   `json:"changed"`
}

// handleVerifyPayment implements POST /payments/{reference}/verify.
//
// This is what stops a payment being stuck on "pending" forever when there is
// no webhook configured: we ask Chapa for the CURRENT state, store it, and
// return the updated record. Chapa is the source of truth; our copy is just a
// cache of it.
//
// The currency must match, and the amount must be ours, before we accept any
// status. "Ours" means either an exact match or Chapa's amount minus its
// service fee, because Chapa can add that fee on top (100 recorded can come
// back as amount 103, service_fee 3). Everything else is refused, so a
// mismatched or mixed-up reference can never mark the wrong payment as paid.
func (a *application) handleVerifyPayment(w http.ResponseWriter, r *http.Request) {
	reference := r.PathValue("reference")

	payment, ok := a.loadPayment(w, reference, "payment not found")
	if !ok {
		return
	}

	verified, err := a.chapa.Verify(r.Context(), payment.Reference)
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa verify failed: "+err.Error())
		return
	}

	// Log what Chapa actually said so a mismatch is diagnosable from the logs
	// alone. Money fields and our own reference only - no keys, no customer data.
	logVerification(payment.Reference, verified)

	if !strings.EqualFold(verified.Currency, payment.Currency) {
		log.Printf("chapa verify: CURRENCY MISMATCH reference=%s recorded=%s verified=%s",
			payment.Reference, payment.Currency, verified.Currency)
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"currency mismatch: chapa says %s, we recorded %s",
			verified.Currency, payment.Currency))
		return
	}

	// Accept an exact match, or Chapa's amount with its service fee removed.
	// Everything else is a genuine mismatch.
	if !amountMatches(payment.Amount, *verified) {
		log.Printf("chapa verify: AMOUNT MISMATCH reference=%s recorded=%d verified_amount=%d service_fee=%d net=%d",
			payment.Reference, payment.Amount,
			verified.Amount, verified.ServiceFee, verified.Amount-verified.ServiceFee)
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"amount mismatch: chapa says %d (service_fee %d, net %d), we recorded %d",
			verified.Amount, verified.ServiceFee, verified.Amount-verified.ServiceFee, payment.Amount))
		return
	}

	newStatus := localStatusFromChapa(verified.Status)
	changed, err := a.store.SetStatus(payment.Reference, newStatus)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update payment")
		return
	}

	updated, ok := a.loadPayment(w, payment.Reference, "payment not found")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, verifyResponse{
		Payment:     updated,
		ChapaStatus: verified.Status,
		Changed:     changed,
	})
}

// validate checks the input before we ever talk to Chapa.
func (r *initializeRequest) validate() error {
	if r.Amount < 100 {
		return errors.New("amount must be an integer of at least 100 cents (100 = 1.00)")
	}
	if !supportedCurrencies[strings.ToUpper(strings.TrimSpace(r.Currency))] {
		return errors.New("currency must be one of ETB, USD, UGX, DJF")
	}
	email := strings.TrimSpace(r.Email)
	if email == "" || !strings.Contains(email, "@") {
		return errors.New("email is required and must contain @")
	}
	return nil
}

// newReference makes a unique, URL-safe reference using crypto/rand.
// 6 random bytes -> 12 hex characters, plus the "ref_" prefix = 16 chars,
// which stays under Chapa's 20-character merchant_reference limit.
func newReference() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "ref_" + hex.EncodeToString(b), nil
}

// decodeJSON reads a size-limited JSON body into v.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if dec.More() {
		return errors.New("body must contain a single JSON object")
	}
	return nil
}

// writeError sends a small {"error": "..."} JSON reply.
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// lastPathSegment returns the final part of a URL path, for example
// "https://checkout.chapa.global/CH0Vn2VASWCi" -> "CH0Vn2VASWCi".
func lastPathSegment(rawURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		return trimmed[i+1:]
	}
	return trimmed
}
