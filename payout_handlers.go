package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

// maxReferenceChars is Chapa's limit for a merchant reference (payouts and
// payments alike).
const maxReferenceChars = 20

// payoutRequest is the JSON body OUR POST /payouts accepts.
type payoutRequest struct {
	Amount        int64  `json:"amount"` // integer cents
	Currency      string `json:"currency"`
	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"`
	BankSlug      string `json:"bank_slug"`
	Reference     string `json:"reference,omitempty"` // optional; we generate one when empty
	Reason        string `json:"reason,omitempty"`
}

// verifyPayoutResponse is the body of POST /payouts/{reference}/verify.
type verifyPayoutResponse struct {
	Payout
	Changed bool `json:"changed"`
}

// handleListBanks implements GET /banks.
//
// The list is ALWAYS fetched from Chapa, never kept in a table in this code, so
// a bank_slug can never go stale. bank_slug (not a bank_code) is what
// POST /payouts expects. Inactive banks are hidden unless ?all=1.
func (a *application) handleListBanks(w http.ResponseWriter, r *http.Request) {
	country := strings.TrimSpace(r.URL.Query().Get("country"))
	if country == "" {
		country = "ET"
	}

	banks, err := a.chapa.PayoutBanks(r.Context(), country)
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa banks failed: "+err.Error())
		return
	}

	includeInactive := r.URL.Query().Get("all") == "1"
	visible := make([]PayoutBank, 0, len(banks))
	for _, b := range banks {
		if !b.IsActive && !includeInactive {
			continue
		}
		visible = append(visible, b)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"country": country,
		"banks":   visible,
	})
}

// handleBalance implements GET /balance. Amounts are integer cents.
func (a *application) handleBalance(w http.ResponseWriter, r *http.Request) {
	currency := normalizeCurrency(r.URL.Query().Get("currency"))
	if currency == "" {
		currency = "ETB"
	}

	available, ledger, err := a.chapa.Balances(r.Context(), currency)
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa balance failed: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"currency":          currency,
		"available_balance": available,
		"ledger_balance":    ledger,
	})
}

// handleCreatePayout implements POST /payouts.
//
// The order of the checks matters, and so does the order of the writes:
//
//  1. validate the input
//  2. look the bank up in Chapa's live list    (never a hard-coded bank_code)
//  3. check the amount against the bank limits and our available balance
//  4. save the payout as "pending" FIRST       (the unique reference guard)
//  5. call Chapa with Idempotency-Key = reference
//
// The record deliberately stays "pending" even when Chapa accepts it. A
// successful creation only means the request was taken, not that the money
// arrived, so only verify or the payout.* webhook may move it to paid/failed.
func (a *application) handleCreatePayout(w http.ResponseWriter, r *http.Request) {
	var req payoutRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	currency := normalizeCurrency(req.Currency)
	bankSlug := strings.TrimSpace(req.BankSlug)

	bank, err := a.findActiveBank(r, bankSlug)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := checkBankLimits(bank, req.Amount); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.checkPayoutCap(req.Amount); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Never try to send more than we hold. Chapa rejects an underfunded transfer
	// anyway, but the error it returns is not always clear and we would rather
	// say so ourselves.
	available, _, err := a.chapa.Balances(r.Context(), currency)
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa balance failed: "+err.Error())
		return
	}
	if req.Amount > available {
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"amount %d is more than the available balance %d", req.Amount, available))
		return
	}

	reference := strings.TrimSpace(req.Reference)
	if reference == "" {
		reference, err = newPayoutReference()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not create a reference")
			return
		}
	}

	now := time.Now().UTC()
	payout := &Payout{
		Reference:     reference,
		Amount:        req.Amount,
		Currency:      currency,
		Status:        StatusPending,
		AccountName:   strings.TrimSpace(req.AccountName),
		AccountNumber: strings.TrimSpace(req.AccountNumber),
		BankSlug:      bankSlug,
		BankName:      bank.BankName,
		Reason:        strings.TrimSpace(req.Reason),
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	// Save BEFORE calling Chapa. Create refuses a reference we have already
	// used, and that refusal is the real guard against sending the same payout
	// twice - two requests racing on one reference cannot both get through.
	if err := a.payouts.Create(payout); err != nil {
		writeError(w, http.StatusConflict, "this reference has already been used: "+reference)
		return
	}

	// Reusing the reference as the Idempotency-Key means a retry of this same
	// payout replays Chapa's first response instead of sending money again.
	result, err := a.chapa.CreatePayout(r.Context(), CreatePayoutRequest{
		Amount:   payout.Amount,
		Currency: payout.Currency,
		// v2 takes the destination as a nested "account" object, not as flat
		// account_name/account_number/bank_slug fields.
		Account: PayoutAccountRequest{
			AccountName:   payout.AccountName,
			AccountNumber: payout.AccountNumber,
			BankSlug:      payout.BankSlug,
			BankName:      payout.BankName,
		},
		MerchantReference: payout.Reference,
		Reason:            payout.Reason,
	}, payout.Reference)
	if err != nil {
		// Only a 4xx is a REFUSAL: Chapa answered "no", so the payout does not
		// exist and the record can be closed as failed with Chapa's own words on
		// it. Everything else (a timeout, a network error, a 5xx, an answer we
		// could not read) means the payout MIGHT exist, and the record is left
		// PENDING on purpose: calling it failed would hide money that actually
		// left the account. POST /payouts/{reference}/verify settles those.
		if isDefiniteRejection(err) {
			a.recordPayoutFailure(payout.Reference, err)
		}
		log.Printf("chapa payout create failed for %s: %v", payout.Reference, err)
		writeChapaPayoutError(w, "chapa payout failed: ", err)
		return
	}

	if err := a.payouts.SetChapaState(payout.Reference, result.ChapaReference, result.Status); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save payout")
		return
	}

	stored, ok := a.loadPayout(w, payout.Reference, "payout not found")
	if !ok {
		return
	}
	writeJSON(w, http.StatusCreated, stored)
}

// loadPayout is the payout twin of application.loadPayment: it fetches a payout
// and writes the reply itself when it cannot, so callers stay short.
//   - no such reference -> 404 with notFoundMessage (same text as before);
//   - the lookup failed -> 500, because answering "not found" when we could not
//     look would misreport a payout that may well exist, and this is the money
//     going out side of the API.
func (a *application) loadPayout(w http.ResponseWriter, reference, notFoundMessage string) (Payout, bool) {
	payout, err := a.payouts.Get(reference)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, notFoundMessage)
		return Payout{}, false
	}
	if err != nil {
		log.Printf("could not read payout %s: %s", reference, ScrubSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "could not read payout")
		return Payout{}, false
	}
	return payout, true
}

// handleGetPayout implements GET /payouts/{reference}.
// It returns the LOCAL status we stored; it does not call Chapa.
func (a *application) handleGetPayout(w http.ResponseWriter, r *http.Request) {
	payout, ok := a.loadPayout(w, r.PathValue("reference"), "payout not found")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, payout)
}

// handleVerifyPayout implements POST /payouts/{reference}/verify.
//
// This is how a payout leaves "pending" when there is no webhook configured.
// Chapa is the source of truth; our copy is a cache of it.
//
// The currency must match and the amount must match EXACTLY. That is stricter
// than the payment check on purpose: for a payout the fee is charged separately
// rather than folded into the amount, so the amount we sent is the amount the
// recipient must receive.
//
// A mismatch therefore can never end in "paid" - but when Chapa itself reports the
// payout as failed/cancelled, the row is closed as failed with the mismatch
// recorded, because that is the only way such a row can ever leave "pending".
func (a *application) handleVerifyPayout(w http.ResponseWriter, r *http.Request) {
	reference := r.PathValue("reference")

	payout, ok := a.loadPayout(w, reference, "payout not found")
	if !ok {
		return
	}

	verified, err := a.chapa.VerifyPayout(r.Context(), payout.Reference)
	if err != nil {
		// Chapa has no payout with this reference. For a row that never made it
		// past creation - Chapa refused the create, or it died before an answer
		// arrived - this is the end of the story, and it is the ONLY way to close
		// such a row without editing the database by hand.
		//
		// See settleMissingPayout for why this is safe, and why it waits.
		if isPayoutNotFound(err) && payout.Status == StatusPending &&
			time.Since(payout.CreatedAt) >= payoutNotFoundGrace {
			a.settleMissingPayout(w, payout, err)
			return
		}
		writeError(w, http.StatusBadGateway, "chapa payout verify failed: "+err.Error())
		return
	}

	logPayoutVerification(payout.Reference, verified)

	if !strings.EqualFold(verified.Currency, payout.Currency) {
		log.Printf("chapa payout verify: CURRENCY MISMATCH reference=%s recorded=%s verified=%s",
			payout.Reference, payout.Currency, verified.Currency)
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"currency mismatch: chapa says %s, we recorded %s", verified.Currency, payout.Currency))
		return
	}

	if verified.Amount != payout.Amount && localStatusFromChapa(verified.Status) != StatusFailed {
		log.Printf("chapa payout verify: AMOUNT MISMATCH reference=%s recorded=%d verified=%d service_fee=%d chapa_status=%s",
			payout.Reference, payout.Amount, verified.Amount, verified.ServiceFee, verified.Status)
		writeError(w, http.StatusConflict,
			amountMismatchMessage(verified.Amount, payout.Amount, verified.ServiceFee, payout.Currency))
		return
	}

	// Keep Chapa's own reference and raw status fresh, then map the status.
	if err := a.payouts.SetChapaState(payout.Reference, verified.ChapaReference, verified.Status); err != nil {
		writeError(w, http.StatusInternalServerError, "could not update payout")
		return
	}

	newStatus := localStatusFromChapa(verified.Status)

	// A mismatch normally ends above with 409 and changes nothing, so the row stays
	// pending and "paid" stays out of reach. The one exception is a payout Chapa
	// itself says is over (failed/cancelled/blocked/reversed): that cannot be money
	// delivered at the wrong amount, and refusing to record it would leave the row
	// pending forever with no way to close it. So it is closed as failed, with the
	// discrepancy written into failure_reason rather than swallowed.
	var changed bool
	if verified.Amount != payout.Amount {
		log.Printf("chapa payout verify: AMOUNT MISMATCH reference=%s recorded=%d verified=%d service_fee=%d chapa_status=%s -> closing as failed",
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

	updated, ok := a.loadPayout(w, payout.Reference, "payout not found")
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, verifyPayoutResponse{Payout: updated, Changed: changed})
}

// bulkPayoutBody is the JSON body OUR POST /payouts/bulk accepts.
//
// "title" is our own human-readable label for the batch. It is NOT a Chapa v2
// field, so it is never forwarded: the v2 bulk body is an "items" array plus an
// optional top-level "currency".
type bulkPayoutBody struct {
	Title    string           `json:"title,omitempty"`
	Currency string           `json:"currency"`
	Payouts  []bulkPayoutLine `json:"payouts"`
}

// bulkPayoutLine is one payout inside our bulk body.
type bulkPayoutLine struct {
	Amount        int64  `json:"amount"`
	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"`
	BankSlug      string `json:"bank_slug"`
	Reference     string `json:"reference,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// bulkPayoutsDisabledMessage is the answer POST /payouts/bulk gives while bulk
// payouts are switched off, and it is deliberately blunt about why.
//
// Measured on Chapa's test API: two items of amount 1000 (1000 cents = 10.00 ETB)
// produced batch BULK_T__1798458928816 whose items Chapa itself reports as 100000
// cents = 1,000.00 ETB, while the very same 1000 sent to POST /v2/payouts settled
// at 10.00 ETB. Both endpoints are documented as taking integer cents
// (docs.chapa.global/docs/v2/payouts/payout and .../payouts/bulk-payout), so
// either the bulk endpoint or its documentation is wrong. Until Chapa says which,
// a bulk request is a request to send 100 times the intended money, and refusing
// it is the only safe thing to do. A single payout is unaffected and is what the
// message tells the caller to use.
const bulkPayoutsDisabledMessage = "bulk payouts are temporarily disabled: Chapa's bulk endpoint created a batch at 100x the amount we sent (1000 cents became 1,000.00 ETB), so one bulk request could send 100 times the intended money. Send the payouts one at a time with POST /payouts instead; bulk returns once Chapa confirms what its endpoint takes."

// handleCreateBulkPayout implements POST /payouts/bulk.
//
// Every line is validated and saved as its own "pending" payout first, then the
// whole batch goes to Chapa in one request. The batch is all-or-nothing: if any
// line is invalid, or any reference has been used before, nothing is sent.
//
// The whole endpoint is behind BulkPayoutsEnabled, which is OFF by default - see
// bulkPayoutsDisabledMessage. The refusal happens before the body is even read, so
// a request that reaches a switched-off server cannot save a row, call Chapa, or
// leave anything behind to reconcile.
func (a *application) handleCreateBulkPayout(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.BulkPayoutsEnabled {
		writeError(w, http.StatusServiceUnavailable, bulkPayoutsDisabledMessage)
		return
	}

	var body bulkPayoutBody
	if err := decodeJSON(w, r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.Payouts) == 0 {
		writeError(w, http.StatusBadRequest, "payouts must contain at least one entry")
		return
	}

	currency := normalizeCurrency(body.Currency)
	if currency == "" {
		currency = "ETB"
	}
	if currency != "ETB" {
		writeError(w, http.StatusBadRequest, "currency must be ETB")
		return
	}

	// Validate the WHOLE batch first. Nothing is written until every line has
	// passed: bank limits (in buildBulkLine), the hard cap below, and the
	// references (checked atomically by CreateAll). A batch that fails anywhere
	// saves no rows at all.
	records := make([]*Payout, 0, len(body.Payouts))
	items := make([]BulkPayoutItem, 0, len(body.Payouts))
	var total int64

	for i, line := range body.Payouts {
		payout, item, err := a.buildBulkLine(r, currency, line)
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("payouts[%d]: %v", i, err))
			return
		}
		records = append(records, payout)
		items = append(items, item)
		total += payout.Amount
	}

	// The batch total has to respect the same hard cap as a single payout.
	if err := a.checkPayoutCap(total); err != nil {
		writeError(w, http.StatusBadRequest, "batch total: "+err.Error())
		return
	}

	available, _, err := a.chapa.Balances(r.Context(), currency)
	if err != nil {
		writeError(w, http.StatusBadGateway, "chapa balance failed: "+err.Error())
		return
	}
	if total > available {
		writeError(w, http.StatusConflict, fmt.Sprintf(
			"the batch total %d is more than the available balance %d", total, available))
		return
	}

	// Save every line in ONE atomic step. CreateAll checks all references (and
	// rejects a reference used twice inside the batch) BEFORE inserting any of
	// them, so a bad batch leaves nothing behind.
	if err := a.payouts.CreateAll(records); err != nil {
		writeError(w, http.StatusConflict, "could not create the batch: "+err.Error())
		return
	}

	// One idempotency key for the whole batch. "title" is OUR own label for the
	// batch and is deliberately not forwarded: POST /v2/payouts/bulk has no title
	// field (the v2 body is "items" plus an optional top-level "currency").
	batchKey, err := newPayoutReference()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create a reference")
		return
	}

	raw, err := a.chapa.CreateBulkPayout(r.Context(), currency, items, batchKey)
	if err != nil {
		// Chapa refuses a batch as a unit, so a REFUSAL (4xx) closes every line of
		// the batch as failed, with the same reason on each. Anything else leaves
		// all the lines pending, because the batch may exist; each line is then
		// settled with POST /payouts/{reference}/verify.
		if isDefiniteRejection(err) {
			a.recordBatchFailure(records, err)
		}
		log.Printf("chapa bulk payout create failed: %v", err)
		writeChapaPayoutError(w, "chapa bulk payout failed: ", err)
		return
	}

	// The lines stay "pending", like single payouts, and each one is reconciled
	// with POST /payouts/{reference}/verify.
	writeJSON(w, http.StatusCreated, map[string]any{
		"status":  StatusPending,
		"payouts": records,
		"chapa":   raw,
	})
}

// buildBulkLine validates one line of a bulk payout and turns it into both our
// record and Chapa's item.
func (a *application) buildBulkLine(r *http.Request, currency string, line bulkPayoutLine) (*Payout, BulkPayoutItem, error) {
	req := payoutRequest{
		Amount:        line.Amount,
		Currency:      currency,
		AccountName:   line.AccountName,
		AccountNumber: line.AccountNumber,
		BankSlug:      line.BankSlug,
		Reference:     line.Reference,
		Reason:        line.Reason,
	}
	if err := req.validate(); err != nil {
		return nil, BulkPayoutItem{}, err
	}

	bankSlug := strings.TrimSpace(line.BankSlug)
	bank, err := a.findActiveBank(r, bankSlug)
	if err != nil {
		return nil, BulkPayoutItem{}, err
	}

	// The same per-line rules the single-payout path applies: the bank's own
	// min/max and our hard cap. Skipping them here would let a single bad line
	// fail the whole batch only after every line was already saved.
	if err := checkBankLimits(bank, line.Amount); err != nil {
		return nil, BulkPayoutItem{}, err
	}
	if err := a.checkPayoutCap(line.Amount); err != nil {
		return nil, BulkPayoutItem{}, err
	}

	reference := strings.TrimSpace(line.Reference)
	if reference == "" {
		reference, err = newPayoutReference()
		if err != nil {
			return nil, BulkPayoutItem{}, errors.New("could not create a reference")
		}
	}

	now := time.Now().UTC()
	payout := &Payout{
		Reference:     reference,
		Amount:        line.Amount,
		Currency:      currency,
		Status:        StatusPending,
		AccountName:   strings.TrimSpace(line.AccountName),
		AccountNumber: strings.TrimSpace(line.AccountNumber),
		BankSlug:      bankSlug,
		BankName:      bank.BankName,
		Reason:        strings.TrimSpace(line.Reason),
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	return payout, BulkPayoutItem{
		Amount:   payout.Amount,
		Currency: payout.Currency,
		// v2 takes each destination as a nested "account" object.
		Account: PayoutAccountRequest{
			AccountName:   payout.AccountName,
			AccountNumber: payout.AccountNumber,
			BankSlug:      payout.BankSlug,
			BankName:      payout.BankName,
		},
		MerchantReference: payout.Reference,
		Reason:            payout.Reason,
	}, nil
}

// findActiveBank looks a bank_slug up in Chapa's live bank list.
//
// This is the reason there is no bank table in this code: the slug has to come
// from Chapa or it could point at the wrong institution. An unknown or inactive
// slug is refused before any money is involved.
func (a *application) findActiveBank(r *http.Request, slug string) (PayoutBank, error) {
	banks, err := a.chapa.PayoutBanks(r.Context(), "ET")
	if err != nil {
		return PayoutBank{}, fmt.Errorf("could not fetch the bank list from chapa: %w", err)
	}

	for _, b := range banks {
		if !strings.EqualFold(b.BankSlug, slug) {
			continue
		}
		if !b.IsActive {
			return PayoutBank{}, fmt.Errorf("bank %q is not active for payouts", slug)
		}
		return b, nil
	}
	return PayoutBank{}, fmt.Errorf("unknown bank_slug %q - use GET /banks to see the valid ones", slug)
}

// transfersDisabledMessage is what we answer when Chapa has the payouts
// (transfers) product switched off for the whole business. Chapa's own wording
// ("API transfers are disabled for this business") arrives as a 400 and reads
// like a problem with the request we just sent, so it is replaced with something
// that says who has to do what. The reference is mentioned because it has already
// been used up by the attempt, so a retry with the same one is refused.
const transfersDisabledMessage = "payouts are not enabled on the Chapa account: " +
	"enable API transfers in the Chapa dashboard, or ask Chapa support to enable them; " +
	"then retry with a new reference"

// writeChapaPayoutError turns a failed Chapa payout call into the HTTP reply.
//
// Everything is passed through unchanged - 502 with Chapa's own message - except
// the transfers-disabled case, which is an account configuration problem rather
// than a bad gateway, and is worth its own sentence.
func writeChapaPayoutError(w http.ResponseWriter, prefix string, err error) {
	if errors.Is(err, errTransfersDisabled) {
		writeError(w, http.StatusServiceUnavailable, transfersDisabledMessage)
		return
	}
	writeError(w, http.StatusBadGateway, prefix+err.Error())
}

// amountMismatchReason is the failure_reason stored on a payout whose amount does
// not match Chapa's answer, when Chapa also says the payout is over.
//
// Both numbers are written out in full on purpose. The 100x finding that switched
// bulk payouts off (1000 cents recorded, 100000 cents at Chapa) is exactly the case
// this records, and a future reader has to be able to see what was compared without
// re-running the call or digging through logs.
func amountMismatchReason(chapaStatus string, chapaAmount, recordedAmount int64) string {
	return fmt.Sprintf(
		"chapa reports the payout as %s and its amount does not match what we recorded: chapa says %d cents, we recorded %d cents - closed as failed, never as paid",
		chapaStatus, chapaAmount, recordedAmount)
}

// formatCents renders integer cents the way a human reads money: 100000 -> 1000.00.
// It is display only - the stored and transmitted value stays the integer.
func formatCents(cents int64) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	return fmt.Sprintf("%s%d.%02d", sign, cents/100, cents%100)
}

// amountMismatchMessage is the 409 body when Chapa's payout amount disagrees with
// what we recorded.
//
// The old text ("chapa says 100000, we recorded 1000") is accurate but reads like a
// formatting bug, so it sends the reader looking in the wrong place. This one spells
// out both amounts in cents AND in the currency, and - when the two are exactly a
// factor of 100 apart - names the known bulk-payout discrepancy outright, so the next
// person does not have to redo the investigation. It also says what actually happened
// to the row, because "did this just mark my payout paid?" is the first thing anyone
// asks after a 409 from a verify endpoint.
func amountMismatchMessage(chapaAmount, recordedAmount, serviceFee int64, currency string) string {
	money := func(cents int64) string {
		if currency == "" {
			return formatCents(cents)
		}
		return formatCents(cents) + " " + currency
	}

	msg := fmt.Sprintf(
		"amount mismatch: chapa says %d cents (%s, service_fee %d cents), we recorded %d cents (%s); nothing was changed and the payout stays pending",
		chapaAmount, money(chapaAmount), serviceFee, recordedAmount, money(recordedAmount))

	// Only claim the known defect when the numbers really are 100x apart.
	if recordedAmount > 0 && chapaAmount == recordedAmount*100 {
		msg += " - exactly 100x, the known bulk-payout discrepancy: cancel the batch at Chapa (or ask Chapa to correct the amount), then verify again"
	}
	return msg
}

// recordPayoutFailure closes one payout as failed, with Chapa's own text as the
// reason. It never touches the HTTP reply: the caller has already decided what to
// answer, and a failure to record the failure must not change that answer.
func (a *application) recordPayoutFailure(reference string, cause error) {
	changed, err := a.payouts.MarkFailed(reference, cause.Error())
	if err != nil {
		// The payout stays pending. That is the safe way to fail: verify can still
		// settle it later, and nothing has claimed the payout never happened.
		log.Printf("could not mark payout %s as failed: %s", reference, ScrubSecrets(err.Error()))
		return
	}
	log.Printf("payout %s marked failed (changed=%v): %v", reference, changed, cause)
}

// recordBatchFailure closes every line of a rejected bulk batch as failed, in one
// step, with the same reason on each. Chapa refuses a batch as a unit, so its
// lines are closed as a unit rather than one by one.
func (a *application) recordBatchFailure(records []*Payout, cause error) {
	references := make([]string, 0, len(records))
	for _, p := range records {
		references = append(references, p.Reference)
	}

	changed, err := a.payouts.MarkFailedAll(references, cause.Error())
	if err != nil {
		log.Printf("could not mark the %d lines of a rejected batch as failed: %s",
			len(references), ScrubSecrets(err.Error()))
		return
	}
	log.Printf("%d of %d lines of a rejected batch marked failed: %v",
		changed, len(references), cause)
}

// settleMissingPayout closes a stale, still-pending payout that Chapa has no
// record of, and answers exactly like a normal verify.
//
// Verify says "not found" for the very reference a create would have carried, and
// that reference is what Chapa keys a payout by - so a payout we had created would
// be found by it. Combined with the two guards in the caller (the row is still
// pending, so no answer ever said "created", and it is older than
// payoutNotFoundGrace, so the create cannot still be in flight), the conclusion is
// that the payout never left. A payout that never left is not "pending", it is
// failed.
func (a *application) settleMissingPayout(w http.ResponseWriter, payout Payout, cause error) {
	reason := "chapa has no payout with this reference: " + cause.Error()

	changed, err := a.payouts.MarkFailed(payout.Reference, reason)
	if err != nil {
		log.Printf("could not mark payout %s as failed: %s", payout.Reference, ScrubSecrets(err.Error()))
		writeError(w, http.StatusInternalServerError, "could not update payout")
		return
	}

	updated, ok := a.loadPayout(w, payout.Reference, "payout not found")
	if !ok {
		return
	}
	log.Printf("payout %s: chapa has no such payout, recorded as failed (changed=%v)",
		payout.Reference, changed)
	writeJSON(w, http.StatusOK, verifyPayoutResponse{Payout: updated, Changed: changed})
}

// payoutNotFoundGrace is how old a pending payout has to be before verify may
// treat Chapa's "Payout not found" as final.
//
// It must be comfortably longer than chapaTimeout: a create request that is still
// in flight may have been accepted, and Chapa's index may simply not show it yet,
// so acting on "not found" too early could write off a payout that does exist. One
// timeout plus a wide margin (2 minutes against a 15-second timeout) leaves no
// request in flight, and anything younger is answered with the usual 502 and left
// pending.
const payoutNotFoundGrace = 2 * time.Minute

// checkBankLimits enforces one bank's own min/max, taken from Chapa's live list.
// Both payout paths go through it so a single payout and a bulk line are held to
// exactly the same rules.
func checkBankLimits(bank PayoutBank, amount int64) error {
	if amount < bank.MinAmount || (bank.MaxAmount > 0 && amount > bank.MaxAmount) {
		return fmt.Errorf("amount %d is outside the limits for %s (%d to %d)",
			amount, bank.BankName, bank.MinAmount, bank.MaxAmount)
	}
	return nil
}

// checkPayoutCap enforces OUR OWN ceiling, MAX_PAYOUT_CENTS, on top of Chapa's
// bank limits. It applies to a single payout and to the total of a bulk batch. A
// non-positive cap means "not configured" and is ignored (the server refuses to
// start with a non-positive cap anyway).
func (a *application) checkPayoutCap(amount int64) error {
	if a.cfg.MaxPayoutCents > 0 && amount > a.cfg.MaxPayoutCents {
		return fmt.Errorf("amount %d is more than the configured cap %d (MAX_PAYOUT_CENTS)",
			amount, a.cfg.MaxPayoutCents)
	}
	return nil
}

// validate checks a payout request before we ever talk to Chapa.
func (r *payoutRequest) validate() error {
	if r.Amount < 100 {
		return errors.New("amount must be an integer of at least 100 cents (100 = 1.00)")
	}
	if normalizeCurrency(r.Currency) != "ETB" {
		return errors.New("currency must be ETB")
	}
	if strings.TrimSpace(r.AccountName) == "" {
		return errors.New("account_name is required")
	}

	number := strings.TrimSpace(r.AccountNumber)
	if number == "" {
		return errors.New("account_number is required")
	}
	for _, ch := range number {
		if ch < '0' || ch > '9' {
			return errors.New("account_number must contain digits only")
		}
	}

	if strings.TrimSpace(r.BankSlug) == "" {
		return errors.New("bank_slug is required")
	}
	if ref := strings.TrimSpace(r.Reference); len(ref) > maxReferenceChars {
		return fmt.Errorf("reference must be %d characters or fewer", maxReferenceChars)
	}
	return nil
}

// newPayoutReference makes a unique, URL-safe reference for a payout.
// "po_" + 16 hex characters = 19 characters, inside Chapa's 20-character limit.
// 8 random bytes (64 bits) make an accidental collision far less likely than the
// 6 bytes used for shorter-lived references.
func newPayoutReference() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "po_" + hex.EncodeToString(b), nil
}
