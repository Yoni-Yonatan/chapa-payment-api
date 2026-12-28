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
	WebhookType       string          `json:"webhook_type"` // "payment" | "payout" | "refund"
	Event             string          `json:"event"`        // "payment.success", "payout.failed"
	Status            string          `json:"status"`       // "success"
	Mode              string          `json:"mode"`         // "test" or "live"
	Amount            json.RawMessage `json:"amount"`       // cents, in the major unit; may arrive as a string OR a number
	Currency          string          `json:"currency"`
	MerchantReference string          `json:"merchant_reference"`
	ChapaReference    string          `json:"chapa_reference"`
	Meta              map[string]any  `json:"meta"`

	// Payout-only fields. A payout payload says where the money went.
	PayoutType string              `json:"payout_type"` // "customer_payout" | "merchant_payout" | "bulk_payout"
	Account    *payoutEventAccount `json:"account"`
}

// payoutEventAccount is the destination account carried by a payout webhook.
type payoutEventAccount struct {
	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"`
	BankSlug      string `json:"bank_slug"`
	BankName      string `json:"bank_name"`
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

	// This server is test-mode only (see config.go). A genuinely live event is
	// not ours to act on, so refuse it loudly instead of quietly marking a real
	// payment as paid in a test record.
	if strings.EqualFold(event.Mode, "live") {
		log.Printf("webhook: refusing a live-mode event: %s", event.Event)
		writeError(w, http.StatusBadRequest, "live mode is not enabled on this server")
		return
	}

	// Payout events (payout.success, payout.failed, payout.reversed, ...) are
	// reconciled against the payout store, which is a separate file.
	if event.WebhookType == "payout" || strings.HasPrefix(event.Event, "payout.") {
		a.handlePayoutEvent(w, r, event)
		return
	}

	// We act on EVERY payment event ("payment.success", "payment.failed",
	// "payment.cancelled", ...), because a payment the customer saw fail is
	// just as important to record as one that succeeded. Anything that is not a
	// payment event (refunds, ...) is acknowledged with 200 so Chapa stops
	// retrying something we do not handle.
	if event.WebhookType != "" && event.WebhookType != "payment" {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "event": event.Event})
		return
	}
	if !strings.HasPrefix(event.Event, "payment.") {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "event": event.Event})
		return
	}

	// Find OUR record using the merchant reference we created earlier.
	payment, ok := a.loadPayment(w, event.MerchantReference, "unknown reference")
	if !ok {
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

// handlePayoutEvent processes a payout.* webhook.
//
// The caller has already checked the signature before we get here, and a
// webhook body is still only a signal: the real state comes from
// GET /v2/payouts/{reference}/verify.
//
// Payout webhooks can arrive more than once and out of order, so SetStatus is
// idempotent and "paid" is final. That is what makes it safe to run this
// handler twice for the same event.
func (a *application) handlePayoutEvent(w http.ResponseWriter, r *http.Request, event chapaWebhookEvent) {
	if !strings.HasPrefix(event.Event, "payout.") {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ignored", "event": event.Event})
		return
	}

	payout, ok := a.loadPayout(w, event.MerchantReference, "unknown payout reference")
	if !ok {
		return
	}

	// 4. Confirm the real state with Chapa before changing anything.
	verified, err := a.chapa.VerifyPayout(r.Context(), payout.Reference)
	if err != nil {
		// Verification failed -> change nothing. Return 5xx so Chapa retries.
		log.Printf("webhook: payout verify failed for %s: %v", payout.Reference, err)
		writeError(w, http.StatusBadGateway, "could not verify payout, please retry")
		return
	}

	logPayoutVerification(payout.Reference, verified)

	// The destination account in the payload has to be the one we recorded. If
	// it is not, something is wrong and we would rather fail loudly than mark
	// the wrong payout as delivered.
	if event.Account != nil && !accountsMatch(event.Account.AccountNumber, payout.AccountNumber) {
		log.Printf("webhook: payout ACCOUNT MISMATCH for %s", payout.Reference)
		writeError(w, http.StatusConflict, "account mismatch")
		return
	}

	if !strings.EqualFold(verified.Currency, payout.Currency) {
		log.Printf("webhook: payout CURRENCY MISMATCH for %s: chapa=%s, ours=%s",
			payout.Reference, verified.Currency, payout.Currency)
		writeError(w, http.StatusConflict, "currency mismatch")
		return
	}

	// A payout amount must match EXACTLY. Unlike a payment, Chapa charges its
	// fee separately instead of adding it on top of the amount, so there is no
	// service-fee allowance to make here.
	//
	// The one exception, shared with POST /payouts/{reference}/verify, is a payout
	// Chapa itself says is over (failed/cancelled/...): a mismatch must never end in
	// "paid", but such a row still has to be closable, so it is closed as failed
	// with both amounts written down. See amountMismatchReason.
	mismatch := verified.Amount != payout.Amount
	newStatus := localStatusFromChapa(verified.Status)
	if mismatch && newStatus != StatusFailed {
		log.Printf("webhook: payout AMOUNT MISMATCH for %s: recorded=%d verified=%d service_fee=%d chapa_status=%s",
			payout.Reference, payout.Amount, verified.Amount, verified.ServiceFee, verified.Status)
		writeError(w, http.StatusConflict, "amount mismatch")
		return
	}

	if err := a.payouts.SetChapaState(payout.Reference, verified.ChapaReference, verified.Status); err != nil {
		writeError(w, http.StatusInternalServerError, "could not update payout")
		return
	}

	// 5. Store the confirmed status. A duplicate changes nothing, and a late
	// "payout.failed" can never un-pay a payout that already succeeded.
	var changed bool
	if mismatch {
		log.Printf("webhook: payout AMOUNT MISMATCH for %s: recorded=%d verified=%d service_fee=%d chapa_status=%s -> closing as failed",
			payout.Reference, payout.Amount, verified.Amount, verified.ServiceFee, verified.Status)
		changed, err = a.payouts.MarkFailed(payout.Reference,
			amountMismatchReason(verified.Status, verified.Amount, payout.Amount))
	} else {
		changed, err = a.payouts.SetStatus(payout.Reference, newStatus)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update payout")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"chapa_status":  verified.Status,
		"payout_status": newStatus,
		"changed":       changed,
	})
}

// accountsMatch compares two account numbers leniently: spaces and dashes are
// ignored, because Chapa may echo the number formatted differently from the way
// we sent it.
//
// A masked number (for example "****1234") cannot be compared at all, so it is
// treated as "no opinion" rather than as a mismatch - otherwise every webhook
// would be rejected and Chapa would retry forever.
func accountsMatch(want, got string) bool {
	if strings.Contains(want, "*") || strings.Contains(got, "*") {
		return true
	}
	w := digitsOnly(want)
	g := digitsOnly(got)
	if w == "" || g == "" {
		return true
	}
	return w == g
}

// digitsOnly keeps just the digits of s.
func digitsOnly(s string) string {
	var b strings.Builder
	for _, ch := range s {
		if ch >= '0' && ch <= '9' {
			b.WriteRune(ch)
		}
	}
	return b.String()
}
