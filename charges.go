package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// Direct charge: collecting a payment from our OWN UI by pushing a request to a
// specific mobile wallet, instead of sending the customer to Chapa's checkout
// page.
//
// The endpoints (API v2):
//
//	GET  /v2/payments/methods         - which methods are enabled for us
//	POST /v2/payments/direct          - start a charge
//	POST /v2/payments/direct/validate - poll (USSD) or submit an OTP (OTP)
//	GET  /v2/payments/{ref}/verify    - confirm the final state
//
// The docs describe three stages: initiate, authorize, then VERIFY server-side
// before giving the customer anything. Note that v2 has no
// /v2/payments/{reference}/authorize endpoint - validate IS the authorize step.
//
// A charge attempt is stored as an ordinary Payment, so it reuses the existing
// GET /payments/{reference} and POST /payments/{reference}/verify endpoints.

// PaymentMethod is one entry from GET /v2/payments/methods.
//
// CanProcessDirectCharge is what decides whether a method may be used with
// POST /charges. The list is fetched from Chapa rather than hard-coded so a
// method that is not enabled for this account is refused up front with a
// readable message instead of failing confusingly later.
type PaymentMethod struct {
	Name                   string `json:"name"`
	Slug                   string `json:"slug"`
	IsMobileMoney          bool   `json:"is_mobile_money"`
	CanProcessPayments     bool   `json:"can_process_payments"`
	CanProcessDirectCharge bool   `json:"can_process_direct_charge"`
}

// DirectChargeRequest is the body of POST /v2/payments/direct.
type DirectChargeRequest struct {
	PaymentMethod     string    `json:"payment_method"`
	Amount            int64     `json:"amount"` // integer cents, minimum 100
	Currency          string    `json:"currency"`
	MerchantReference string    `json:"merchant_reference,omitempty"` // max 20 chars
	Customer          *Customer `json:"customer,omitempty"`
	CallbackURL       string    `json:"callback_url,omitempty"`
	ReturnURL         string    `json:"return_url,omitempty"`
}

// directChargeResult is the response of POST /v2/payments/direct.
//
// AuthType says what the customer has to do next: "USSD" means Chapa pushed a
// prompt to their phone and we poll validate; anything OTP-shaped means the
// customer must read us the code and we submit it to validate.
type directChargeResult struct {
	AuthType       string `json:"auth_type"`
	ChapaReference string `json:"chapa_reference"`
	PaymentStatus  string `json:"payment_status"` // PENDING right after creation
	RequestID      string `json:"request_id"`
	CreatedAt      string `json:"created_at"`
	ExpiresAt      string `json:"expires_at"`
}

// directValidateRequest is the body of POST /v2/payments/direct/validate.
//
// Reference here is CHAPA's reference (data.chapa_reference), not ours.
// payment_method is required alongside it. otp is only sent for methods that
// need one.
type directValidateRequest struct {
	Reference     string `json:"reference"`
	PaymentMethod string `json:"payment_method"`
	OTP           string `json:"otp,omitempty"`
}

// PaymentMethods lists the payment methods enabled for this account.
func (c *ChapaClient) PaymentMethods(ctx context.Context) ([]PaymentMethod, error) {
	var methods []PaymentMethod
	if err := c.getJSON(ctx, "/payments/methods", &methods); err != nil {
		return nil, err
	}
	return methods, nil
}

// CreateDirectCharge starts a charge against one wallet. The response says how
// the customer must authorize it (auth_type) and returns Chapa's reference.
//
// idempotencyKey stops a retry of the SAME attempt from starting a second
// charge. A genuinely new attempt needs a new reference and a new key.
func (c *ChapaClient) CreateDirectCharge(ctx context.Context, req DirectChargeRequest, idempotencyKey string) (*directChargeResult, error) {
	var out directChargeResult
	if err := c.postJSON(ctx, "/payments/direct", idempotencyKey, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ValidateDirectCharge polls a USSD charge or submits an OTP.
//
// The v2 docs note this endpoint is NOT idempotency-cached, so no key is sent.
// Its response is still not proof of payment: always confirm with Verify.
func (c *ChapaClient) ValidateDirectCharge(ctx context.Context, req directValidateRequest) (*verifyResult, error) {
	var out verifyResult
	if err := c.postJSON(ctx, "/payments/direct/validate", "", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// chargeRequest is the JSON body OUR POST /charges accepts.
//
// The method may be given either as ?type=telebirr on the URL or as "type" in
// the body; the query parameter wins when both are present.
//
// Reference is optional. When it is left empty we create a NEW one, because
// every attempt needs its own: Chapa rejects a reused reference.
type chargeRequest struct {
	Type        string `json:"type"`
	Amount      int64  `json:"amount"`
	Currency    string `json:"currency"`
	Mobile      string `json:"mobile"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	Email       string `json:"email"`
	CallbackURL string `json:"callback_url"`
	ReturnURL   string `json:"return_url"`
	Reference   string `json:"reference"`
}

// chargeResponse is what we send back when a charge has been started.
type chargeResponse struct {
	Reference      string `json:"reference"`
	ChapaReference string `json:"chapa_reference"`
	Status         string `json:"status"`
	AuthType       string `json:"auth_type"`
	ExpiresAt      string `json:"expires_at,omitempty"`
	Next           string `json:"next"`
}

// authorizeChargeRequest is the body of POST /charges/{reference}/authorize.
// Add "otp" only for methods that were started with an OTP auth_type.
type authorizeChargeRequest struct {
	OTP string `json:"otp"`
}

// handleListMethods implements GET /charges/methods.
//
// It answers "which wallets can I use for a direct charge right now?" from
// Chapa's live list, so a client never has to guess a slug. Methods that cannot
// process a direct charge are hidden unless ?all=1.
func (a *application) handleListMethods(w http.ResponseWriter, r *http.Request) {
	methods, err := a.chapa.PaymentMethods(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa payment methods failed: "+err.Error())
		return
	}

	includeAll := r.URL.Query().Get("all") == "1"
	visible := make([]PaymentMethod, 0, len(methods))
	for _, m := range methods {
		if !m.CanProcessDirectCharge && !includeAll {
			continue
		}
		visible = append(visible, m)
	}

	writeJSON(w, http.StatusOK, map[string]any{"methods": visible})
}

// handleCreateCharge implements POST /charges.
//
// Steps:
//  1. validate the input
//  2. check the method against Chapa's live list and its direct-charge flag
//  3. create a NEW reference for this attempt
//  4. save the attempt as "pending"
//  5. call Chapa POST /v2/payments/direct with Idempotency-Key = our reference
//
// The record stays "pending" here: starting a charge does not mean it was paid.
func (a *application) handleCreateCharge(w http.ResponseWriter, r *http.Request) {
	var req chargeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// ?type= wins, so the method can be given in the URL on its own.
	if q := strings.TrimSpace(r.URL.Query().Get("type")); q != "" {
		req.Type = q
	}

	if err := req.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	method, err := a.findDirectChargeMethod(r, req.Type)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	reference := strings.TrimSpace(req.Reference)
	if reference == "" {
		reference, err = newChargeReference()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not create a reference")
			return
		}
	}

	now := time.Now().UTC()
	payment := &Payment{
		Reference:     reference,
		Amount:        req.Amount,
		Currency:      normalizeCurrency(req.Currency),
		Status:        StatusPending,
		CustomerEmail: strings.TrimSpace(req.Email),
		PaymentMethod: method.Slug,
		CustomerPhone: strings.TrimSpace(req.Mobile),
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	// Save BEFORE calling Chapa. Create refuses a reference we have already
	// used, which is what stops one attempt being charged twice.
	if err := a.store.Create(payment); err != nil {
		writeError(w, http.StatusConflict, "this reference has already been used: "+reference)
		return
	}

	// The reference doubles as the Idempotency-Key, so a retry of this same
	// attempt replays Chapa's first response rather than charging again.
	result, err := a.chapa.CreateDirectCharge(r.Context(), DirectChargeRequest{
		PaymentMethod:     method.Slug,
		Amount:            payment.Amount,
		Currency:          payment.Currency,
		MerchantReference: payment.Reference,
		Customer: &Customer{
			FirstName:   strings.TrimSpace(req.FirstName),
			LastName:    strings.TrimSpace(req.LastName),
			Email:       payment.CustomerEmail,
			PhoneNumber: payment.CustomerPhone,
		},
		CallbackURL: req.CallbackURL,
		ReturnURL:   req.ReturnURL,
	}, payment.Reference)
	if err != nil {
		log.Printf("chapa direct charge failed for %s: %v", payment.Reference, err)
		writeError(w, http.StatusBadGateway, "chapa charge failed: "+err.Error())
		return
	}

	if err := a.store.SetChargeCreated(payment.Reference, result.ChapaReference, method.Slug, result.AuthType, payment.CustomerPhone); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save charge")
		return
	}

	next := "submit the customer's OTP to POST /charges/" + payment.Reference + "/authorize"
	if strings.EqualFold(result.AuthType, "USSD") {
		next = "the customer approves the prompt on their phone, then POST /charges/" + payment.Reference + "/authorize"
	}

	writeJSON(w, http.StatusCreated, chargeResponse{
		Reference:      payment.Reference,
		ChapaReference: result.ChapaReference,
		Status:         StatusPending,
		AuthType:       result.AuthType,
		ExpiresAt:      result.ExpiresAt,
		Next:           next,
	})
}

// handleAuthorizeCharge implements POST /charges/{reference}/authorize.
//
// This is Chapa v2's validate step (/v2/payments/direct/validate). It polls a
// USSD charge after the customer has responded to the prompt, or submits the
// OTP for an OTP method.
//
// Whatever validate answers, we then call Verify before recording anything:
// the docs are explicit that verification is the only thing that may be trusted
// before the customer is given value. An OTP is passed straight through and is
// never logged or stored.
func (a *application) handleAuthorizeCharge(w http.ResponseWriter, r *http.Request) {
	reference := r.PathValue("reference")

	payment, ok := a.loadPayment(w, reference, "charge not found")
	if !ok {
		return
	}
	if payment.PaymentMethod == "" || payment.ChapaReference == "" {
		writeError(w, http.StatusConflict, "this reference is not a direct charge")
		return
	}

	var req authorizeChargeRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if _, err := a.chapa.ValidateDirectCharge(r.Context(), directValidateRequest{
		Reference:     payment.ChapaReference,
		PaymentMethod: payment.PaymentMethod,
		OTP:           strings.TrimSpace(req.OTP),
	}); err != nil {
		writeError(w, http.StatusBadGateway, "chapa authorize failed: "+err.Error())
		return
	}

	// Always confirm with verify, whatever validate said.
	verified, err := a.chapa.Verify(r.Context(), payment.Reference)
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa verify failed: "+err.Error())
		return
	}
	logVerification(payment.Reference, verified)

	if !strings.EqualFold(verified.Currency, payment.Currency) {
		log.Printf("chapa charge: CURRENCY MISMATCH reference=%s recorded=%s verified=%s",
			payment.Reference, payment.Currency, verified.Currency)
		writeError(w, http.StatusConflict, "currency mismatch")
		return
	}
	if !amountMatches(payment.Amount, *verified) {
		log.Printf("chapa charge: AMOUNT MISMATCH reference=%s recorded=%d verified_amount=%d service_fee=%d",
			payment.Reference, payment.Amount, verified.Amount, verified.ServiceFee)
		writeError(w, http.StatusConflict, "amount mismatch")
		return
	}

	newStatus := localStatusFromChapa(verified.Status)
	changed, err := a.store.SetStatus(payment.Reference, newStatus)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update charge")
		return
	}

	updated, ok := a.loadPayment(w, payment.Reference, "charge not found")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, verifyResponse{
		Payment:     updated,
		ChapaStatus: verified.Status,
		Changed:     changed,
	})
}

// findDirectChargeMethod checks the requested method against Chapa's live list.
//
// Nothing here is hard-coded: a method we are not enabled for is refused with
// the list of ones we are, which is far more useful than letting Chapa fail the
// charge later.
func (a *application) findDirectChargeMethod(r *http.Request, slug string) (PaymentMethod, error) {
	methods, err := a.chapa.PaymentMethods(r.Context())
	if err != nil {
		return PaymentMethod{}, fmt.Errorf("could not fetch the payment methods from chapa: %w", err)
	}

	enabled := make([]string, 0, len(methods))
	for _, m := range methods {
		if !m.CanProcessDirectCharge {
			continue
		}
		enabled = append(enabled, m.Slug)
		if strings.EqualFold(m.Slug, slug) {
			return m, nil
		}
	}

	return PaymentMethod{}, fmt.Errorf(
		"payment method %q cannot be used for a direct charge on this account; enabled methods are: %s",
		slug, strings.Join(enabled, ", "))
}

// validate checks a charge request before we ever talk to Chapa.
func (r *chargeRequest) validate() error {
	if strings.TrimSpace(r.Type) == "" {
		return errors.New("type is required (the payment method, for example telebirr)")
	}
	if r.Amount < 100 {
		return errors.New("amount must be an integer of at least 100 cents (100 = 1.00)")
	}
	if normalizeCurrency(r.Currency) != "ETB" {
		return errors.New("currency must be ETB for a direct charge")
	}

	mobile := strings.TrimSpace(r.Mobile)
	if mobile == "" {
		return errors.New("mobile is required")
	}
	for _, ch := range strings.TrimPrefix(mobile, "+") {
		if ch < '0' || ch > '9' {
			return errors.New("mobile must be digits only (a leading + is allowed)")
		}
	}

	if ref := strings.TrimSpace(r.Reference); len(ref) > maxReferenceChars {
		return fmt.Errorf("reference must be %d characters or fewer", maxReferenceChars)
	}
	return nil
}

// newChargeReference makes a unique reference for ONE charge attempt.
//
// Chapa rejects a reused reference outright, so a retry has to carry a new one:
// a retry is a new attempt, not a replay of the old one.
func newChargeReference() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "ch_" + hex.EncodeToString(b), nil
}
