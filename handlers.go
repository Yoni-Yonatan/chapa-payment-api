package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// maxBodyBytes caps how big a request body we are willing to read (1 MiB).
const maxBodyBytes = 1 << 20

// application holds the shared pieces every handler needs.
type application struct {
	cfg   Config
	store *Store
	chapa *ChapaClient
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

	payment, ok := a.store.Get(reference)
	if !ok {
		writeError(w, http.StatusNotFound, "payment not found")
		return
	}
	writeJSON(w, http.StatusOK, payment)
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
