package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
)

// chapaWebhookEvent is the Chapa v2 webhook body. In v2 the interesting
// fields sit at the TOP LEVEL of the JSON (there is no "data" wrapper).
type chapaWebhookEvent struct {
	WebhookType       string          `json:"webhook_type"` // "payment"
	Event             string          `json:"event"`        // "payment.success"
	Status            string          `json:"status"`       // "success"
	Mode              string          `json:"mode"`         // "test" or "live"
	Amount            json.RawMessage `json:"amount"`       // cents, in the major unit; may arrive as a string OR a number
	Currency          string          `json:"currency"`
	MerchantReference string          `json:"merchant_reference"`
	ChapaReference    string          `json:"chapa_reference"`
	Meta              map[string]any  `json:"meta"`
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

	// We act on EVERY payment event ("payment.success", "payment.failed",
	// "payment.cancelled", ...), because a payment the customer saw fail is
	// just as important to record as one that succeeded. Anything that is not a
	// payment event (payouts, refunds, ...) is acknowledged with 200 so Chapa
	// stops retrying something we do not handle.
	if event.WebhookType != "" && event.WebhookType != "payment" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "event": event.Event})
		return
	}
	if !strings.HasPrefix(event.Event, "payment.") {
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

	// Log what Chapa actually said so a mismatch is diagnosable from the logs
	// alone. Money fields and our own reference only - no keys, no customer data.
	logVerification(payment.Reference, verified)

	if !strings.EqualFold(verified.Currency, payment.Currency) {
		log.Printf("webhook: CURRENCY MISMATCH for %s: chapa=%s, ours=%s",
			payment.Reference, verified.Currency, payment.Currency)
		writeError(w, http.StatusConflict, "currency mismatch")
		return
	}

	// Accept an exact match, or Chapa's amount with its service fee removed
	// (Chapa can add the fee on top: 100 recorded -> amount 103, service_fee 3).
	if !amountMatches(payment.Amount, *verified) {
		log.Printf("webhook: AMOUNT MISMATCH for %s: recorded=%d verified_amount=%d service_fee=%d net=%d",
			payment.Reference, payment.Amount,
			verified.Amount, verified.ServiceFee, verified.Amount-verified.ServiceFee)
		writeError(w, http.StatusConflict, "amount mismatch")
		return
	}

	// 5. Store the status Chapa just confirmed. A duplicate changes nothing,
	// and because "paid" is final, a late "payment.failed" can never un-pay a
	// payment that already succeeded.
	newStatus := localStatusFromChapa(verified.Status)
	changed, err := a.store.SetStatus(payment.Reference, newStatus)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update payment")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":         "ok",
		"chapa_status":   verified.Status,
		"payment_status": newStatus,
		"changed":        changed,
	})
}
