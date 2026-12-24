package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
)

// chapaWebhookEvent is the Chapa v2 webhook body. In v2 the interesting
// fields sit at the TOP LEVEL of the JSON (there is no "data" wrapper).
type chapaWebhookEvent struct {
	WebhookType       string         `json:"webhook_type"` // "payment"
	Event             string         `json:"event"`        // "payment.success"
	Status            string         `json:"status"`       // "success"
	Mode              string         `json:"mode"`         // "test" or "live"
	Amount            string         `json:"amount"`       // string, in cents
	Currency          string         `json:"currency"`
	MerchantReference string         `json:"merchant_reference"`
	ChapaReference    string         `json:"chapa_reference"`
	Meta              map[string]any `json:"meta"`
}

// handleChapaWebhook implements POST /webhooks/chapa.
//
// The ORDER of these steps is important:
//  1. read the RAW body (size limited)                   -> never parse first
//  2. verify the HMAC-SHA256 signature; wrong/missing = 401
//  3. only now parse the JSON
//  4. ask Chapa to verify; compare status, amount, currency
//  5. mark the payment paid exactly once (duplicates change nothing)
func (a *application) handleChapaWebhook(w http.ResponseWriter, r *http.Request) {
	// 1. Read the RAW bytes, capped in size.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "could not read request body (too large?)")
		return
	}

	// 2. Check the signature BEFORE parsing, over the exact bytes we received.
	signature := r.Header.Get("x-chapa-signature")
	if !validSignature(a.cfg.ChapaWebhookSecret, raw, signature) {
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	// 3. The body is authentic, so it is now safe to parse.
	var event chapaWebhookEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// We only act on successful payments. Acknowledge everything else with
	// 200 so Chapa stops retrying events we do not handle.
	if event.WebhookType != "payment" || event.Event != "payment.success" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "event": event.Event})
		return
	}

	// Find OUR record using the merchant reference we created earlier.
	payment, ok := a.store.Get(event.MerchantReference)
	if !ok {
		writeError(w, http.StatusNotFound, "unknown reference")
		return
	}

	// 4. A webhook body is only a signal. Confirm the real state with Chapa.
	verified, err := a.chapa.Verify(r.Context(), payment.Reference)
	if err != nil {
		// Verification failed -> do NOT mark paid. Return 5xx so Chapa
		// retries the webhook later.
		log.Printf("webhook: verify failed for %s: %v", payment.Reference, err)
		writeError(w, http.StatusBadGateway, "could not verify payment, please retry")
		return
	}

	if verified.Status != "SUCCESS" {
		// Chapa says the payment is not successful (yet). Change nothing.
		writeJSON(w, http.StatusOK, map[string]string{
			"status":       "not_paid",
			"chapa_status": verified.Status,
		})
		return
	}

	if verified.Amount != payment.Amount || verified.Currency != payment.Currency {
		// The amount or currency does not match what we recorded. Refuse.
		log.Printf("webhook: mismatch for %s: chapa=%d %s, ours=%d %s",
			payment.Reference, verified.Amount, verified.Currency, payment.Amount, payment.Currency)
		writeError(w, http.StatusConflict, "amount or currency mismatch")
		return
	}

	// 5. Flip pending -> paid exactly once. "changed" is false on a duplicate.
	changed, err := a.store.MarkPaid(payment.Reference)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update payment")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"changed": changed,
	})
}
