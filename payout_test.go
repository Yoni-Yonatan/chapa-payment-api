package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// A fake Chapa API
// ---------------------------------------------------------------------------

// chapaFake is a small stand-in for the Chapa API.
//
// It matches on the URL path: an exact route wins, otherwise the longest
// registered prefix wins. Every call is recorded, so a test can assert both what
// we sent and what we did NOT send - for example that an invalid payout never
// reached POST /payouts at all.
type chapaFake struct {
	mu       sync.Mutex
	exact    map[string]http.HandlerFunc
	prefixes []fakePrefix
	calls    []string
	bodies   map[string][]byte
	keys     map[string]string
}

type fakePrefix struct {
	prefix  string
	handler http.HandlerFunc
}

func newChapaFake() *chapaFake {
	return &chapaFake{
		exact:  map[string]http.HandlerFunc{},
		bodies: map[string][]byte{},
		keys:   map[string]string{},
	}
}

// handle registers an exact-path route. Registering the same path twice
// overrides the first one, which is how a test replaces a default.
func (f *chapaFake) handle(path string, h http.HandlerFunc) *chapaFake {
	f.exact[path] = h
	return f
}

// handlePrefix registers a route for every path starting with prefix. Like
// handle, registering the same prefix twice overrides the first one.
func (f *chapaFake) handlePrefix(prefix string, h http.HandlerFunc) *chapaFake {
	for i, p := range f.prefixes {
		if p.prefix == prefix {
			f.prefixes[i].handler = h
			return f
		}
	}
	f.prefixes = append(f.prefixes, fakePrefix{prefix: prefix, handler: h})
	return f
}

func (f *chapaFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.bodies[r.URL.Path] = body
	f.keys[r.URL.Path] = r.Header.Get("Idempotency-Key")

	h, ok := f.exact[r.URL.Path]
	if !ok {
		best := ""
		for _, p := range f.prefixes {
			if strings.HasPrefix(r.URL.Path, p.prefix) && len(p.prefix) > len(best) {
				best, h, ok = p.prefix, p.handler, true
			}
		}
	}
	f.mu.Unlock()

	if !ok || h == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "failed",
			"message": "no fake route for " + r.URL.Path,
		})
		return
	}
	h(w, r)
}

// called reports whether any request hit methodPath, for example "POST /payouts".
func (f *chapaFake) called(methodPath string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == methodPath {
			return true
		}
	}
	return false
}

// callsTo counts the requests that hit methodPath.
func (f *chapaFake) callsTo(methodPath string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == methodPath {
			n++
		}
	}
	return n
}

// bodyFor returns the request body last sent to path.
func (f *chapaFake) bodyFor(path string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[path]
}

// keyFor returns the Idempotency-Key last sent to path.
func (f *chapaFake) keyFor(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keys[path]
}

// chapaOK writes a Chapa-style success envelope around data.
func chapaOK(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "success",
		"message": "ok",
		"data":    data,
	})
}

// chapaCreated is chapaOK with a 201, which is what creating something returns.
func chapaCreated(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "success",
		"message": "created",
		"data":    data,
	})
}

// testBanks is the bank list the fake returns. It deliberately includes an
// inactive bank so that path is covered too.
func testBanks() []map[string]any {
	return []map[string]any{
		{
			"bank_name": "Commercial Bank of Ethiopia", "bank_slug": "cbe_bank", "type": "bank",
			"min_amount": 100, "max_amount": 1000000, "is_active": true,
		},
		{
			"bank_name": "Telebirr", "bank_slug": "telebirr", "type": "wallet",
			"min_amount": 100, "max_amount": 100000, "is_active": true,
		},
		{
			"bank_name": "Retired Bank", "bank_slug": "old_bank", "type": "bank",
			"min_amount": 100, "max_amount": 100000, "is_active": false,
		},
	}
}

// payoutData is one Chapa payout object.
func payoutData(status string, amount int64, currency string) map[string]any {
	return map[string]any{
		"chapa_reference":    "CH-PAYOUT-1",
		"merchant_reference": "po_test",
		"amount":             amount,
		"currency":           currency,
		"status":             status,
		"service_fee":        0,
		"account": map[string]any{
			"account_name":   "Abebe Bikila",
			"account_number": "1000123456789",
			"bank_slug":      "cbe_bank",
			"bank_name":      "Commercial Bank of Ethiopia",
		},
	}
}

// newPayoutFake returns a fake Chapa preloaded with the payout endpoints and a
// balance of 20100 cents (201.00 ETB). verifyStatus/verifyAmount are what
// GET /payouts/{ref}/verify reports.
func newPayoutFake(verifyStatus string, verifyAmount int64) *chapaFake {
	f := newChapaFake()

	f.handle("/payouts/banks", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, testBanks())
	})
	f.handle("/balances", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, map[string]any{
			"available_balance": map[string]int64{"ETB": 20100},
			"ledger_balance":    map[string]int64{"ETB": 0},
		})
	})
	f.handle("/payouts", func(w http.ResponseWriter, r *http.Request) {
		// Chapa accepts a payout as PENDING. It is NOT delivered yet.
		chapaCreated(w, payoutData("PENDING", 1000, "ETB"))
	})
	f.handlePrefix("/payouts/", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, payoutData(verifyStatus, verifyAmount, "ETB"))
	})
	return f
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

// newPayoutApp wires an application to fake and returns the payout store.
func newPayoutApp(t *testing.T, fake *chapaFake) (*application, PayoutStore) {
	t.Helper()
	app, _, payouts := newTestAppWithStores(t, fake.ServeHTTP)
	return app, payouts
}

// seedPayout stores a pending payout, created just now.
func seedPayout(t *testing.T, payouts PayoutStore, reference string, amount int64) Payout {
	t.Helper()
	return seedPayoutAt(t, payouts, reference, amount, time.Now().UTC())
}

// seedPayoutAt stores a pending payout whose created_at is createdAt.
//
// The tests that care about AGES use it: how old a pending payout has to be before
// Chapa's "Payout not found" is treated as final is a rule of the payout handler,
// and a test that wants the other side of that line has to build an old row.
func seedPayoutAt(t *testing.T, payouts PayoutStore, reference string, amount int64, createdAt time.Time) Payout {
	t.Helper()
	p := &Payout{
		Reference:     reference,
		Amount:        amount,
		Currency:      "ETB",
		Status:        StatusPending,
		AccountName:   "Abebe Bikila",
		AccountNumber: "1000123456789",
		BankSlug:      "cbe_bank",
		CreatedAt:     createdAt,
		UpdatedAt:     createdAt,
	}
	if err := payouts.Create(p); err != nil {
		t.Fatalf("seedPayout: %v", err)
	}
	return *p
}

// postPayout calls POST /payouts the way the router would.
func postPayout(app *application, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/payouts", strings.NewReader(body))
	rec := httptest.NewRecorder()
	app.handleCreatePayout(rec, req)
	return rec
}

// verifyPayout calls POST /payouts/{reference}/verify.
func verifyPayout(app *application, reference string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/payouts/"+reference+"/verify", nil)
	req.SetPathValue("reference", reference)
	rec := httptest.NewRecorder()
	app.handleVerifyPayout(rec, req)
	return rec
}

// getPayout calls GET /payouts/{reference}.
func getPayout(app *application, reference string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/payouts/"+reference, nil)
	req.SetPathValue("reference", reference)
	rec := httptest.NewRecorder()
	app.handleGetPayout(rec, req)
	return rec
}

// postBulkPayout calls POST /payouts/bulk.
func postBulkPayout(app *application, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/payouts/bulk", strings.NewReader(body))
	rec := httptest.NewRecorder()
	app.handleCreateBulkPayout(rec, req)
	return rec
}

// payoutWebhookBody returns a realistic Chapa v2 payout.* body, signed by the
// caller. The account number is a plain string, like Chapa sends it.
func payoutWebhookBody(event, reference, accountNumber string) []byte {
	return []byte(`{
		"webhook_type": "payout",
		"event": "` + event + `",
		"status": "success",
		"mode": "test",
		"amount": "1000",
		"currency": "ETB",
		"merchant_reference": "` + reference + `",
		"chapa_reference": "CH-PAYOUT-1",
		"payout_type": "customer_payout",
		"account": {
			"account_name": "Abebe Bikila",
			"account_number": "` + accountNumber + `",
			"bank_slug": "cbe_bank"
		}
	}`)
}

// ---------------------------------------------------------------------------
// Pure functions
// ---------------------------------------------------------------------------

// formatCents is display only - the stored and sent value stays the integer - but it
// is what a human reads in a 409, so the awkward cases (sub-unit, whole units,
// trailing zero, negative) are pinned here.
func TestFormatCents(t *testing.T) {
	for _, tc := range []struct {
		cents int64
		want  string
	}{
		{0, "0.00"},
		{1, "0.01"},
		{5, "0.05"},
		{99, "0.99"},
		{100, "1.00"},
		{1000, "10.00"},
		{12345, "123.45"},
		{100000, "1000.00"},
		{-1000, "-10.00"},
	} {
		if got := formatCents(tc.cents); got != tc.want {
			t.Errorf("formatCents(%d) = %q, want %q", tc.cents, got, tc.want)
		}
	}
}

func TestNewPayoutReference_IsUniqueAndShort(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		ref, err := newPayoutReference()
		if err != nil {
			t.Fatalf("newPayoutReference: %v", err)
		}
		if !strings.HasPrefix(ref, "po_") {
			t.Fatalf("reference %q does not start with po_", ref)
		}
		if len(ref) > maxReferenceChars {
			t.Fatalf("reference %q is %d chars, longer than Chapa's limit of %d", ref, len(ref), maxReferenceChars)
		}
		if seen[ref] {
			t.Fatalf("duplicate reference %q", ref)
		}
		seen[ref] = true
	}
}

func TestNewChargeReference_IsUniqueAndShort(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		ref, err := newChargeReference()
		if err != nil {
			t.Fatalf("newChargeReference: %v", err)
		}
		if !strings.HasPrefix(ref, "ch_") {
			t.Fatalf("reference %q does not start with ch_", ref)
		}
		if len(ref) > maxReferenceChars {
			t.Fatalf("reference %q is longer than Chapa's limit of %d", ref, maxReferenceChars)
		}
		if seen[ref] {
			t.Fatalf("duplicate reference %q", ref)
		}
		seen[ref] = true
	}
}

func TestMaskAccountNumber(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"1234", "****"},
		{"1000123456789", "****6789"},
	}
	for _, c := range cases {
		if got := maskAccountNumber(c.in); got != c.want {
			t.Errorf("maskAccountNumber(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAccountsMatch(t *testing.T) {
	cases := []struct {
		name     string
		want     string
		got      string
		expected bool
	}{
		{"identical", "1000123456789", "1000123456789", true},
		{"different formatting", "1000 1234 56789", "1000-1234-56789", true},
		{"different number", "1000123456789", "9999999999", false},
		{"masked payload is not a mismatch", "1000123456789", "****6789", true},
		{"empty payload is not a mismatch", "1000123456789", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := accountsMatch(c.want, c.got); got != c.expected {
				t.Errorf("accountsMatch(%q, %q) = %v, want %v", c.want, c.got, got, c.expected)
			}
		})
	}
}

func TestPayoutRequest_Validate(t *testing.T) {
	valid := func() payoutRequest {
		return payoutRequest{
			Amount:        1000,
			Currency:      "ETB",
			AccountName:   "Abebe Bikila",
			AccountNumber: "1000123456789",
			BankSlug:      "cbe_bank",
		}
	}

	cases := []struct {
		name    string
		mutate  func(*payoutRequest)
		wantErr bool
	}{
		{"valid", func(r *payoutRequest) {}, false},
		{"lower-case currency is fine", func(r *payoutRequest) { r.Currency = "etb" }, false},
		{"amount below the 100 cent floor", func(r *payoutRequest) { r.Amount = 99 }, true},
		{"zero amount", func(r *payoutRequest) { r.Amount = 0 }, true},
		{"negative amount", func(r *payoutRequest) { r.Amount = -500 }, true},
		{"non-ETB currency", func(r *payoutRequest) { r.Currency = "USD" }, true},
		{"missing currency", func(r *payoutRequest) { r.Currency = "" }, true},
		{"missing account name", func(r *payoutRequest) { r.AccountName = "   " }, true},
		{"missing account number", func(r *payoutRequest) { r.AccountNumber = "" }, true},
		{"account number with letters", func(r *payoutRequest) { r.AccountNumber = "1000ABC" }, true},
		{"missing bank slug", func(r *payoutRequest) { r.BankSlug = " " }, true},
		{"reference too long", func(r *payoutRequest) { r.Reference = strings.Repeat("x", 21) }, true},
		{"reference exactly at the limit", func(r *payoutRequest) { r.Reference = strings.Repeat("x", 20) }, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := valid()
			c.mutate(&req)
			err := req.validate()
			if c.wantErr && err == nil {
				t.Fatalf("validate() = nil, want an error")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("validate() = %v, want nil", err)
			}
		})
	}
}

func TestChargeRequest_Validate(t *testing.T) {
	valid := func() chargeRequest {
		return chargeRequest{Type: "telebirr", Amount: 1000, Currency: "ETB", Mobile: "0911223344"}
	}

	cases := []struct {
		name    string
		mutate  func(*chargeRequest)
		wantErr bool
	}{
		{"valid", func(r *chargeRequest) {}, false},
		{"leading plus is allowed", func(r *chargeRequest) { r.Mobile = "+251911223344" }, false},
		{"missing type", func(r *chargeRequest) { r.Type = "" }, true},
		{"amount below the floor", func(r *chargeRequest) { r.Amount = 99 }, true},
		{"non-ETB currency", func(r *chargeRequest) { r.Currency = "USD" }, true},
		{"missing mobile", func(r *chargeRequest) { r.Mobile = "" }, true},
		{"mobile with letters", func(r *chargeRequest) { r.Mobile = "0911ABC" }, true},
		{"reference too long", func(r *chargeRequest) { r.Reference = strings.Repeat("x", 21) }, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := valid()
			c.mutate(&req)
			err := req.validate()
			if c.wantErr && err == nil {
				t.Fatalf("validate() = nil, want an error")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("validate() = %v, want nil", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Payout store
// ---------------------------------------------------------------------------

func TestPayoutStore_Create_RejectsDuplicateReference(t *testing.T) {
	store := newTestPayoutStore(t)

	p := &Payout{Reference: "po_1", Amount: 100, Currency: "ETB", Status: StatusPending}
	if err := store.Create(p); err != nil {
		t.Fatalf("first Create: %v", err)
	}

	// A second payout with the same reference is how money gets sent twice, so
	// it must be refused.
	if err := store.Create(&Payout{Reference: "po_1", Amount: 100, Currency: "ETB", Status: StatusPending}); err == nil {
		t.Fatal("second Create with the same reference succeeded, want an error")
	}
}

func TestPayoutStore_SetStatus_IsIdempotent(t *testing.T) {
	store := newTestPayoutStore(t)
	if err := store.Create(&Payout{Reference: "po_1", Amount: 100, Currency: "ETB", Status: StatusPending}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	changed, err := store.SetStatus("po_1", StatusPaid)
	if err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	if !changed {
		t.Fatal("first SetStatus reported changed=false, want true")
	}

	changed, err = store.SetStatus("po_1", StatusPaid)
	if err != nil {
		t.Fatalf("second SetStatus: %v", err)
	}
	if changed {
		t.Fatal("second SetStatus reported changed=true, want false")
	}
}

func TestPayoutStore_SetStatus_PaidIsFinal(t *testing.T) {
	store := newTestPayoutStore(t)
	if err := store.Create(&Payout{Reference: "po_1", Amount: 100, Currency: "ETB", Status: StatusPaid}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	changed, err := store.SetStatus("po_1", StatusFailed)
	if err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	if changed {
		t.Fatal("a paid payout moved back to failed, want it left alone")
	}

	got, _ := store.Get("po_1")
	if got.Status != StatusPaid {
		t.Fatalf("status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestPayoutStore_MarkPayoutPaid_OnlyOnce(t *testing.T) {
	store := newTestPayoutStore(t)
	if err := store.Create(&Payout{Reference: "po_1", Amount: 100, Currency: "ETB", Status: StatusPending}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	first, err := store.MarkPayoutPaid("po_1")
	if err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}
	second, err := store.MarkPayoutPaid("po_1")
	if err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}
	if !first || second {
		t.Fatalf("first = %v, second = %v; want true then false", first, second)
	}
}

func TestPayoutStore_UnknownReference_IsAnError(t *testing.T) {
	store := newTestPayoutStore(t)

	if _, err := store.SetStatus("po_nope", StatusPaid); err == nil {
		t.Fatal("SetStatus on an unknown payout succeeded, want an error")
	}
	if err := store.SetChapaState("po_nope", "CH1", "PENDING"); err == nil {
		t.Fatal("SetChapaState on an unknown payout succeeded, want an error")
	}
}

// TestPayoutStore_SurvivesReload used to live here: it wrote three payouts to a
// JSON file, built a second store over the same file and checked they were still
// there. Storage is PostgreSQL now, so that property is covered by
// TestPostgresPayouts_SurvivesANewConnection in pg_store_test.go, which is a
// stronger version of the same idea (the data outlives the process, not just the
// struct).

// Get must hand back a copy, so a caller cannot change stored state by accident.
func TestPayoutStore_GetReturnsACopy(t *testing.T) {
	store := newTestPayoutStore(t)
	if err := store.Create(&Payout{Reference: "po_1", Amount: 100, Currency: "ETB", Status: StatusPending}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, _ := store.Get("po_1")
	got.Status = StatusPaid // change the copy only

	again, _ := store.Get("po_1")
	if again.Status != StatusPending {
		t.Fatalf("stored status = %q, want %q (Get must return a copy)", again.Status, StatusPending)
	}
}

// ---------------------------------------------------------------------------
// POST /payouts
// ---------------------------------------------------------------------------

func TestPayouts_RejectsUnknownBankSlug(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"made_up_bank","reference":"po_test"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payouts") {
		t.Fatal("an unknown bank reached Chapa; it must be rejected here")
	}
	if _, ok := payoutStored(t, payouts, "po_test"); ok {
		t.Fatal("a rejected payout was saved")
	}
}

func TestPayouts_RejectsInactiveBank(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"old_bank","reference":"po_test"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payouts") {
		t.Fatal("an inactive bank reached Chapa")
	}
}

func TestPayouts_RejectsAmountAboveAvailableBalance(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)

	// The fake balance is 20100, so 20101 is one cent too much.
	rec := postPayout(app, `{"amount":20101,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payouts") {
		t.Fatal("an over-balance payout reached Chapa")
	}
	if _, ok := payoutStored(t, payouts, "po_test"); ok {
		t.Fatal("an over-balance payout was saved")
	}
}

func TestPayouts_RejectsAmountBelowBankMinimum(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":50,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
}

func TestPayouts_Create_SavesPendingAndSendsIdempotencyKey(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe Bikila","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}

	// Chapa accepted it, but "accepted" is not "delivered": the record stays
	// pending until verify or a webhook says otherwise.
	got, ok := payoutStored(t, payouts, "po_test")
	if !ok {
		t.Fatal("the payout was not saved")
	}
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q right after creation", got.Status, StatusPending)
	}
	if got.ChapaStatus != "PENDING" {
		t.Fatalf("chapa_status = %q, want %q", got.ChapaStatus, "PENDING")
	}
	if got.ChapaReference != "CH-PAYOUT-1" {
		t.Fatalf("chapa_reference = %q, want %q", got.ChapaReference, "CH-PAYOUT-1")
	}
	if got.BankName != "Commercial Bank of Ethiopia" {
		t.Fatalf("bank_name = %q, want it resolved from Chapa's bank list", got.BankName)
	}

	if key := fake.keyFor("/payouts"); key != "po_test" {
		t.Fatalf("Idempotency-Key = %q, want %q", key, "po_test")
	}

	// The body we sent must use Chapa v2's shape: the destination is a nested
	// "account" object holding the slug we were given - never a flat top-level
	// bank_slug, and never a hard-coded one.
	sent := fake.bodyFor("/payouts")
	var shape struct {
		MerchantReference string `json:"merchant_reference"`
		Currency          string `json:"currency"`
		Account           struct {
			AccountName   string `json:"account_name"`
			AccountNumber string `json:"account_number"`
			BankSlug      string `json:"bank_slug"`
		} `json:"account"`
	}
	if err := json.Unmarshal(sent, &shape); err != nil {
		t.Fatalf("decode the body we sent: %v", err)
	}
	if shape.Account.BankSlug != "cbe_bank" || shape.MerchantReference != "po_test" || shape.Currency != "ETB" {
		t.Fatalf("sent %+v, want account.bank_slug=cbe_bank merchant_reference=po_test currency=ETB", shape)
	}
	if shape.Account.AccountNumber != "1000123456789" || shape.Account.AccountName != "Abebe Bikila" {
		t.Fatalf("account object = %+v, want the name and number we were given", shape.Account)
	}

	// There must be NO flat top-level destination fields: that was the older
	// API's shape and v2 does not accept it.
	var flat map[string]json.RawMessage
	if err := json.Unmarshal(sent, &flat); err != nil {
		t.Fatalf("decode the body we sent: %v", err)
	}
	for _, field := range []string{"bank_slug", "account_number", "account_name"} {
		if _, present := flat[field]; present {
			t.Fatalf("body has a flat top-level %q; v2 wants it inside \"account\"", field)
		}
	}
}

func TestPayouts_DuplicateReference_Returns409AndDoesNotCallChapa(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payouts") {
		t.Fatal("a duplicate reference reached Chapa; Create must stop it first")
	}
}

func TestPayouts_Create_ChapaRefusal_MarksTheRecordFailed(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "error", "message": "insufficient balance"})
	})
	app, payouts := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
	}

	// A 4xx is a REFUSAL: Chapa answered, and the answer was "no", so the payout
	// cannot have been created. The record is closed as failed and carries Chapa's
	// own words, so nobody has to go looking through the logs for the reason.
	got, ok := payoutStored(t, payouts, "po_test")
	if !ok {
		t.Fatal("the payout was not saved")
	}
	if got.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
	}
	if !strings.Contains(got.FailureReason, "insufficient balance") {
		t.Fatalf("failure_reason = %q, want Chapa's own message in it", got.FailureReason)
	}
}

// ---------------------------------------------------------------------------
// Chapa has the payouts product switched off for the business
// ---------------------------------------------------------------------------
//
// When the account does not have transfers enabled, Chapa answers
// POST /v2/payouts with 400 "API transfers are disabled for this business" and
// code INVALID_VALUE. That is an account setting, not a bad request, so it is
// answered with 503 and a sentence saying who has to do what. Everything else
// still passes Chapa's own wording through untouched.

// refuseTransfersDisabled answers the way Chapa does for a business without the
// transfers product: HTTP 400 with the INVALID_VALUE envelope.
func refuseTransfersDisabled(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "error",
		"message": "API transfers are disabled for this business",
		"error":   map[string]any{"code": "INVALID_VALUE", "details": nil},
	})
}

// transfersDisabledFake returns a fake Chapa whose payout endpoints refuse the
// way a business without the transfers product does.
func transfersDisabledFake() *chapaFake {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts", func(w http.ResponseWriter, r *http.Request) {
		refuseTransfersDisabled(w)
	})
	fake.handle("/payouts/bulk", func(w http.ResponseWriter, r *http.Request) {
		refuseTransfersDisabled(w)
	})
	return fake
}

func TestPayouts_TransfersDisabled_Returns503WithAnActionableMessage(t *testing.T) {
	fake := transfersDisabledFake()
	app, payouts := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body: %s)", rec.Code, rec.Body)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "not enabled on the Chapa account") {
		t.Fatalf("body = %s, want it to say payouts are not enabled on the account", body)
	}
	// Chapa's wording reads like a bad request we could fix, so it must not be
	// the whole answer any more.
	if strings.Contains(body, "chapa error (HTTP 400)") {
		t.Fatalf("body = %s, want the raw 400 pass-through to be replaced", body)
	}

	// The row is closed as failed and keeps Chapa's own text as the reason: the 400
	// is a refusal, so the payout demonstrably never left - and the reference is
	// spent, which is what stops a retry from sending it twice.
	got, ok := payoutStored(t, payouts, "po_test")
	if !ok {
		t.Fatal("the payout was not saved")
	}
	if got.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
	}
	if !strings.Contains(got.FailureReason, "API transfers are disabled for this business") {
		t.Fatalf("failure_reason = %q, want Chapa's own message in it", got.FailureReason)
	}
	if !strings.Contains(got.FailureReason, "400") {
		t.Fatalf("failure_reason = %q, want the HTTP status in it", got.FailureReason)
	}
}

func TestPayouts_Bulk_TransfersDisabled_ReturnsTheSame503(t *testing.T) {
	fake := transfersDisabledFake()
	app, payouts := newPayoutApp(t, fake)

	body := `{"title":"December payouts","currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_bulk1"},
		{"amount":1000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"telebirr","reference":"po_bulk2"}
	]}`

	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body: %s)", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "not enabled on the Chapa account") {
		t.Fatalf("body = %s, want the actionable message", rec.Body)
	}

	// A refused batch is refused as a UNIT, so every line of it is closed as
	// failed with the same reason - not one line at a time, and not left pending.
	for _, reference := range []string{"po_bulk1", "po_bulk2"} {
		got, ok := payoutStored(t, payouts, reference)
		if !ok {
			t.Fatalf("%s was not saved", reference)
		}
		if got.Status != StatusFailed {
			t.Fatalf("%s status = %q, want %q", reference, got.Status, StatusFailed)
		}
		if !strings.Contains(got.FailureReason, "API transfers are disabled for this business") {
			t.Fatalf("%s failure_reason = %q, want Chapa's own message in it", reference, got.FailureReason)
		}
	}
}

// Anything that is not the transfers-disabled message keeps the old HTTP
// behaviour: 502 with Chapa's own words. This is the guard against the special
// case swallowing every other Chapa error. The ROW, though, is still failed - the
// 400 is a refusal like any other.
func TestPayouts_OtherChapaErrors_KeepChapaWording(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "error",
			"message": "The account number is not valid for bank name",
			"error":   map[string]any{"code": "INVALID_VALUE", "details": nil},
		})
	})
	app, payouts := newPayoutApp(t, fake)

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_test"}`)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "The account number is not valid for bank name") {
		t.Fatalf("body = %s, want Chapa's own message passed through", rec.Body)
	}

	got, ok := payoutStored(t, payouts, "po_test")
	if !ok {
		t.Fatal("the payout was not saved")
	}
	if got.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
	}
	if !strings.Contains(got.FailureReason, "The account number is not valid for bank name") {
		t.Fatalf("failure_reason = %q, want Chapa's own message in it", got.FailureReason)
	}
}

// The wording has changed between Chapa API versions and one of them uses a
// curly apostrophe, so the match is deliberately loose.
func TestIsTransfersDisabledMessage_MatchesChapaWording(t *testing.T) {
	cases := []struct {
		message string
		want    bool
	}{
		{"API transfers are disabled for this business", true},
		{"API Transfers Are Disabled For This Business", true},
		{"  api transfers are disabled for this business  ", true},
		{"Transfer API isn\u2019t available now, please contact us", true}, // curly apostrophe
		{"Transfer API isn't available now, please contact us", true},
		{"Transfer API is not available right now", true},
		{"insufficient balance", false},
		{"Payout not found", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := isTransfersDisabledMessage(tc.message); got != tc.want {
			t.Errorf("isTransfersDisabledMessage(%q) = %v, want %v", tc.message, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// A refusal closes the payout; an unknown leaves it pending
// ---------------------------------------------------------------------------
//
// The distinction is the whole point: if Chapa REFUSED the request (4xx) the payout
// cannot exist and the row is failed, with Chapa's own explanation on it. If Chapa
// never answered (timeout, connection error) or answered 5xx, the payout may exist,
// and the row must stay pending - writing "failed" over a payout that actually left
// would hide money that moved.

func TestIsDefiniteRejection_OnlyAFourXXCounts(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"400", &chapaAPIError{statusCode: 400, message: "bad request"}, true},
		{"404", &chapaAPIError{statusCode: 404, message: "Payout not found"}, true},
		{"409", &chapaAPIError{statusCode: 409, message: "duplicate"}, true},
		{"422", &chapaAPIError{statusCode: 422, message: "unprocessable"}, true},
		{"500", &chapaAPIError{statusCode: 500, message: "internal"}, false},
		{"502", &chapaAPIError{statusCode: 502, message: "bad gateway"}, false},
		{"503", &chapaAPIError{statusCode: 503, message: "gateway"}, false},
		{"timeout", errors.New("chapa request failed: context deadline exceeded"), false},
		{"connection refused", errors.New("chapa request failed: dial tcp: connection refused"), false},
		{"unreadable body", errors.New("chapa returned HTTP 400 with an unreadable body"), false},
		{"envelope says error", errors.New(`chapa returned status "error": could not process`), false},
		{"nil", nil, false},
	}

	for _, tc := range cases {
		if got := isDefiniteRejection(tc.err); got != tc.want {
			t.Errorf("isDefiniteRejection(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestIsPayoutNotFound_NeedsAFourXXAndTheWords(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"400 not found", &chapaAPIError{statusCode: 400, message: "Payout not found"}, true},
		{"404 Payout Not Found", &chapaAPIError{statusCode: 404, message: "PAYOUT NOT FOUND"}, true},
		{"400 other message", &chapaAPIError{statusCode: 400, message: "The account number is not valid"}, false},
		{"400 transfers disabled", &chapaAPIError{statusCode: 400, message: "API transfers are disabled for this business"}, false},
		{
			// A 5xx says nothing about whether the payout exists, even when it
			// happens to contain the words.
			"500 not found",
			&chapaAPIError{statusCode: 500, message: "Payout not found"},
			false,
		},
		{"untyped error", errors.New("Payout not found"), false},
		{"nil", nil, false},
	}

	for _, tc := range cases {
		if got := isPayoutNotFound(tc.err); got != tc.want {
			t.Errorf("isPayoutNotFound(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// AMBIGUOUS = Chapa did not say "no". A 5xx, an answer we could not read, and even
// a 2xx whose envelope reports an error all leave room for the payout to exist, so
// the row is left pending with no failure_reason and verify has to settle it.
func TestPayouts_AmbiguousChapaFailure_LeavesTheRowPending(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "chapa 500",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "error", "message": "internal server error"})
			},
		},
		{
			name: "chapa 503 with a body we cannot read",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, "<html>bad gateway</html>")
			},
		},
		{
			name: "2xx whose envelope says error",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "error", "message": "could not process"})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newPayoutFake("SUCCESS", 1000)
			fake.handle("/payouts", tc.handler)
			app, payouts := newPayoutApp(t, fake)

			body := `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_ambiguous"}`
			rec := postPayout(app, body)

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), "chapa payout failed:") {
				t.Fatalf("body = %s, want the usual chapa payout failed prefix", rec.Body)
			}

			got, ok := payoutStored(t, payouts, "po_ambiguous")
			if !ok {
				t.Fatal("the payout was not saved")
			}
			if got.Status != StatusPending {
				t.Fatalf("status = %q, want %q: chapa never said no, so the payout may exist",
					got.Status, StatusPending)
			}
			if got.FailureReason != "" {
				t.Fatalf("failure_reason = %q, want it empty while the outcome is unknown", got.FailureReason)
			}

			// The reference is spent either way: a retry cannot send it twice.
			again := postPayout(app, body)
			if again.Code != http.StatusConflict {
				t.Fatalf("retry status = %d, want 409 (body: %s)", again.Code, again.Body)
			}
		})
	}
}

// A create that times out is the case the whole rule exists for: Chapa may have
// accepted the payout and be sending it right now, and we never saw the answer.
func TestPayouts_ChapaTimeout_LeavesTheRowPending(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts", func(w http.ResponseWriter, r *http.Request) {
		// Chapa accepts the request but is too slow to answer within our timeout.
		time.Sleep(300 * time.Millisecond)
		chapaCreated(w, payoutData("PENDING", 1000, "ETB"))
	})
	app, payouts := newPayoutApp(t, fake)
	app.chapa.http = &http.Client{Timeout: 20 * time.Millisecond}

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_timeout"}`)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
	}

	got, ok := payoutStored(t, payouts, "po_timeout")
	if !ok {
		t.Fatal("the payout was not saved")
	}
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q: a create that timed out may still exist at chapa",
			got.Status, StatusPending)
	}
	if got.FailureReason != "" {
		t.Fatalf("failure_reason = %q, want it empty while the outcome is unknown", got.FailureReason)
	}
}

// A reference that ended up failed is spent: posting it again is refused before
// Chapa is called, so a retry can never send the same payout twice. Trying again
// means a NEW reference - which is accepted and reaches Chapa normally.
func TestPayouts_FailedReference_IsSpentAndANewOneWorks(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)

	// The first attempt is refused the way a business without transfers is refused;
	// every later attempt is accepted, so the test can show both halves.
	var attempts int64
	fake.handle("/payouts", func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt64(&attempts, 1) == 1 {
			refuseTransfersDisabled(w)
			return
		}
		chapaCreated(w, payoutData("PENDING", 1000, "ETB"))
	})
	app, payouts := newPayoutApp(t, fake)

	body := `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_spent"}`

	first := postPayout(app, body)
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status = %d, want 503 (body: %s)", first.Code, first.Body)
	}
	stored, ok := payoutStored(t, payouts, "po_spent")
	if !ok {
		t.Fatal("the payout was not saved")
	}
	if stored.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", stored.Status, StatusFailed)
	}
	calls := fake.callsTo("POST /payouts")
	if calls != 1 {
		t.Fatalf("chapa calls = %d, want 1", calls)
	}

	// Same reference again: refused as already used, and Chapa is NOT called - the
	// request must never reach the point where money could move a second time.
	second := postPayout(app, body)
	if second.Code != http.StatusConflict {
		t.Fatalf("retry status = %d, want 409 (body: %s)", second.Code, second.Body)
	}
	if !strings.Contains(second.Body.String(), "this reference has already been used: po_spent") {
		t.Fatalf("body = %s, want the reference-already-used message", second.Body)
	}
	if now := fake.callsTo("POST /payouts"); now != calls {
		t.Fatalf("chapa calls = %d after a retry of a spent reference, want %d", now, calls)
	}

	// Nor may the retry rewrite the reason on the row.
	after, _ := payoutStored(t, payouts, "po_spent")
	if after.Status != StatusFailed || after.FailureReason != stored.FailureReason {
		t.Fatalf("row changed on a refused retry: %+v", after)
	}

	// A new reference is a new attempt: it is accepted, saved as pending, and gets
	// as far as Chapa.
	fresh := postPayout(app, strings.Replace(body, "po_spent", "po_fresh", 1))
	if fresh.Code != http.StatusCreated {
		t.Fatalf("new reference status = %d, want 201 (body: %s)", fresh.Code, fresh.Body)
	}
	if now := fake.callsTo("POST /payouts"); now != calls+1 {
		t.Fatalf("chapa calls = %d, want %d", now, calls+1)
	}
	freshStored, ok := payoutStored(t, payouts, "po_fresh")
	if !ok {
		t.Fatal("the new payout was not saved")
	}
	if freshStored.Status != StatusPending {
		t.Fatalf("new payout status = %q, want %q", freshStored.Status, StatusPending)
	}
}

// ---------------------------------------------------------------------------
// POST /payouts/{reference}/verify
// ---------------------------------------------------------------------------

func TestPayouts_Verify_MovesPendingToPaid(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	rec := verifyPayout(app, "po_test")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPaid {
		t.Fatalf("status = %q, want %q", got.Status, StatusPaid)
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["changed"] != true {
		t.Fatalf("changed = %v, want true", resp["changed"])
	}
}

func TestPayouts_Verify_IsIdempotent(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	if rec := verifyPayout(app, "po_test"); rec.Code != http.StatusOK {
		t.Fatalf("first verify status = %d, want 200", rec.Code)
	}

	rec := verifyPayout(app, "po_test")
	if rec.Code != http.StatusOK {
		t.Fatalf("second verify status = %d, want 200", rec.Code)
	}

	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["changed"] != false {
		t.Fatalf("second verify changed = %v, want false", resp["changed"])
	}
}

// The payout fee is charged separately, so the amount must match EXACTLY -
// unlike a payment, where Chapa may add its fee on top.
func TestPayouts_Verify_AmountMismatch_StaysPending(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1030) // Chapa says 1030, we recorded 1000
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	rec := verifyPayout(app, "po_test")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want it left at %q", got.Status, StatusPending)
	}
}

// The 100x case, in both directions. A bulk line recorded at 1000 cents that Chapa
// holds at 100000 cents is exactly what po_run_b1/po_run_b2 look like, and the rule
// has to cut both ways:
//
//   - Chapa says SUCCESS at the wrong amount -> never "paid", row stays pending.
//   - Chapa says CANCELLED (the payout is over) -> the row closes as failed, with
//     both numbers in failure_reason. Without this the row could never leave
//     "pending" through any code path, and "paid" would be the only alternative -
//     which is the one answer that must be impossible.
func TestPayouts_Verify_100xMismatch(t *testing.T) {
	t.Run("chapa says SUCCESS: stays pending, never paid", func(t *testing.T) {
		fake := newPayoutFake("SUCCESS", 100000)
		app, payouts := newPayoutApp(t, fake)
		seedPayout(t, payouts, "po_bulk1", 1000)

		rec := verifyPayout(app, "po_bulk1")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
		}

		// The 409 has to be readable by a human: both amounts in cents AND in
		// ETB, what happened to the row, and the known 100x case named outright.
		msg := rec.Body.String()
		for _, want := range []string{
			"chapa says 100000 cents (1000.00 ETB",
			"we recorded 1000 cents (10.00 ETB)",
			"nothing was changed and the payout stays pending",
			"exactly 100x",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("body = %s, want it to contain %q", msg, want)
			}
		}

		got, _ := payouts.Get("po_bulk1")
		if got.Status != StatusPending {
			t.Fatalf("status = %q, want %q", got.Status, StatusPending)
		}
		// The message promises nothing changed, so nothing may have changed.
		if got.ChapaStatus != "" || got.FailureReason != "" {
			t.Fatalf("chapa_status = %q, failure_reason = %q, want both untouched",
				got.ChapaStatus, got.FailureReason)
		}
	})

	// The 100x hint must only appear when it is TRUE. A plain mismatch (a wrong
	// amount that is not a factor of 100) gets the amounts, not the story.
	t.Run("a mismatch that is not 100x says nothing about bulk", func(t *testing.T) {
		fake := newPayoutFake("SUCCESS", 1030)
		app, payouts := newPayoutApp(t, fake)
		seedPayout(t, payouts, "po_test", 1000)

		rec := verifyPayout(app, "po_test")
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
		}
		msg := rec.Body.String()
		if !strings.Contains(msg, "chapa says 1030 cents (10.30 ETB") {
			t.Fatalf("body = %s, want both amounts spelled out", msg)
		}
		if strings.Contains(msg, "100x") {
			t.Fatalf("body = %s, must not claim the 100x bulk case for 1030 vs 1000", msg)
		}
	})

	t.Run("chapa says CANCELLED: closes as failed with both amounts recorded", func(t *testing.T) {
		fake := newPayoutFake("CANCELLED", 100000)
		app, payouts := newPayoutApp(t, fake)
		seedPayout(t, payouts, "po_bulk1", 1000)

		rec := verifyPayout(app, "po_bulk1")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
		}

		got, _ := payouts.Get("po_bulk1")
		if got.Status != StatusFailed {
			t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
		}
		if got.ChapaStatus != "CANCELLED" {
			t.Fatalf("chapa_status = %q, want CANCELLED", got.ChapaStatus)
		}
		for _, want := range []string{"CANCELLED", "100000", "1000"} {
			if !strings.Contains(got.FailureReason, want) {
				t.Fatalf("failure_reason = %q, want it to mention %q", got.FailureReason, want)
			}
		}
	})

	t.Run("a matching amount still settles as paid", func(t *testing.T) {
		fake := newPayoutFake("SUCCESS", 1000)
		app, payouts := newPayoutApp(t, fake)
		seedPayout(t, payouts, "po_bulk1", 1000)

		if rec := verifyPayout(app, "po_bulk1"); rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
		}
		if got, _ := payouts.Get("po_bulk1"); got.Status != StatusPaid {
			t.Fatalf("status = %q, want %q", got.Status, StatusPaid)
		}
	})
}

func TestPayouts_Verify_CurrencyMismatch_StaysPending(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handlePrefix("/payouts/", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, payoutData("SUCCESS", 1000, "USD"))
	})
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	rec := verifyPayout(app, "po_test")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q", got.Status, StatusPending)
	}
}

// REVERSED means the money was sent and came back, so it is not a success.
func TestPayouts_Verify_Reversed_MapsToFailed(t *testing.T) {
	fake := newPayoutFake("REVERSED", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	if rec := verifyPayout(app, "po_test"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
	}
	if got.ChapaStatus != "REVERSED" {
		t.Fatalf("chapa_status = %q, want %q", got.ChapaStatus, "REVERSED")
	}
}

func TestPayouts_Verify_UnknownReference_NotFound(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	rec := verifyPayout(app, "po_nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if fake.called("GET /payouts/po_nope/verify") {
		t.Fatal("we called Chapa for a payout we never recorded")
	}
}

// ---------------------------------------------------------------------------
// Verify settles a payout that Chapa has no record of
// ---------------------------------------------------------------------------
//
// A payout that Chapa refused, or that died before an answer arrived, sits at
// "pending" with no chapa_reference. Its reference is spent, so it can never be
// sent again, and there is nothing left to wait for - except proof that Chapa has
// no such payout, which is exactly what verify returns. This is the only path that
// closes such a row, and it is deliberately gated: only a row that is still pending
// AND old enough for its create request to be over is settled.

// chapaPayoutNotFound answers verify the way Chapa does for a reference it has no
// payout for: HTTP 400 with "Payout not found" (400, not 404).
func chapaPayoutNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":  "error",
		"message": "Payout not found",
		"error":   map[string]any{"code": "NOT_FOUND", "details": nil},
	})
}

// verifyNotFoundFake is a fake Chapa that has no payout for reference.
func verifyNotFoundFake(reference string) *chapaFake {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts/"+reference+"/verify", func(w http.ResponseWriter, r *http.Request) {
		chapaPayoutNotFound(w)
	})
	return fake
}

// verifyPayoutBody is the body of POST /payouts/{reference}/verify.
type verifyPayoutBody struct {
	Payout
	Changed bool `json:"changed"`
}

func decodeVerifyPayoutBody(t *testing.T, rec *httptest.ResponseRecorder) verifyPayoutBody {
	t.Helper()
	var resp verifyPayoutBody
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode verify response: %v (body: %s)", err, rec.Body)
	}
	return resp
}

func TestPayouts_VerifyChapaNotFound_MarksAStalePayoutFailed(t *testing.T) {
	fake := verifyNotFoundFake("po_stale")
	app, payouts := newPayoutApp(t, fake)

	// Older than the grace period, so no create request can still be in flight.
	seedPayoutAt(t, payouts, "po_stale", 1000, time.Now().UTC().Add(-2*payoutNotFoundGrace))

	rec := verifyPayout(app, "po_stale")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	resp := decodeVerifyPayoutBody(t, rec)
	if resp.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", resp.Status, StatusFailed)
	}
	if !resp.Changed {
		t.Fatal("changed = false, want true: this verify is what closed the payout")
	}
	if !strings.Contains(resp.FailureReason, "Payout not found") {
		t.Fatalf("failure_reason = %q, want Chapa's answer in it", resp.FailureReason)
	}

	// It is stored, not just reported.
	got, ok := payoutStored(t, payouts, "po_stale")
	if !ok {
		t.Fatal("the payout disappeared")
	}
	if got.Status != StatusFailed {
		t.Fatalf("stored status = %q, want %q", got.Status, StatusFailed)
	}

	// Verifying again asks Chapa again, and Chapa still has nothing; the row is
	// already settled, so nothing is rewritten and the reason stays the original one.
	second := verifyPayout(app, "po_stale")
	if second.Code != http.StatusBadGateway {
		t.Fatalf("second verify status = %d, want 502 (body: %s)", second.Code, second.Body)
	}
	after, _ := payoutStored(t, payouts, "po_stale")
	if after.Status != StatusFailed || after.FailureReason != got.FailureReason {
		t.Fatalf("a second verify rewrote the row: %+v", after)
	}
}

// A row young enough that its create could still be in flight is NOT settled:
// Chapa's index may simply not show the payout yet, and writing it off as failed
// could hide money that is on its way out.
func TestPayouts_VerifyChapaNotFound_LeavesAFreshPayoutPending(t *testing.T) {
	fake := verifyNotFoundFake("po_fresh")
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_fresh", 1000) // created now

	rec := verifyPayout(app, "po_fresh")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
	}

	got, ok := payoutStored(t, payouts, "po_fresh")
	if !ok {
		t.Fatal("the payout disappeared")
	}
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q: the create may still be in flight", got.Status, StatusPending)
	}
	if got.FailureReason != "" {
		t.Fatalf("failure_reason = %q, want it empty", got.FailureReason)
	}
}

// "Not found" is never allowed to undo a delivery, however old the row is.
func TestPayouts_VerifyChapaNotFound_LeavesAPaidPayoutAlone(t *testing.T) {
	fake := verifyNotFoundFake("po_paid")
	app, payouts := newPayoutApp(t, fake)

	seedPayoutAt(t, payouts, "po_paid", 1000, time.Now().UTC().Add(-2*payoutNotFoundGrace))
	if _, err := payouts.MarkPayoutPaid("po_paid"); err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}

	rec := verifyPayout(app, "po_paid")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
	}

	got, ok := payoutStored(t, payouts, "po_paid")
	if !ok {
		t.Fatal("the payout disappeared")
	}
	if got.Status != StatusPaid {
		t.Fatalf("status = %q, want %q: paid is final", got.Status, StatusPaid)
	}
	if got.FailureReason != "" {
		t.Fatalf("failure_reason = %q, want it empty on a paid payout", got.FailureReason)
	}
}

// Verify is still the recovery path in the other direction: if Chapa DOES have the
// payout and reports it delivered, a row that was failed becomes paid.
func TestPayouts_Verify_RecoversAFailedPayoutThatChapaDelivered(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)

	seedPayout(t, payouts, "po_recover", 1000)
	if _, err := payouts.MarkFailed("po_recover", "chapa error (HTTP 400): API transfers are disabled for this business"); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	rec := verifyPayout(app, "po_recover")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	resp := decodeVerifyPayoutBody(t, rec)
	if resp.Status != StatusPaid || !resp.Changed {
		t.Fatalf("status = %q, changed = %v; want %q, true", resp.Status, resp.Changed, StatusPaid)
	}
}

func TestPayouts_Get_UnknownReference_NotFound(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	rec := getPayout(app, "po_nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// GET /banks
// ---------------------------------------------------------------------------

func TestPayouts_ListBanks_HidesInactive(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	req := httptest.NewRequest(http.MethodGet, "/banks", nil)
	rec := httptest.NewRecorder()
	app.handleListBanks(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp struct {
		Banks []PayoutBank `json:"banks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Banks) != 2 {
		t.Fatalf("got %d banks, want 2 (the inactive one must be hidden): %s", len(resp.Banks), rec.Body)
	}
	for _, b := range resp.Banks {
		if b.BankSlug == "old_bank" {
			t.Fatal("an inactive bank was returned")
		}
	}
}

// ---------------------------------------------------------------------------
// POST /payouts/bulk
// ---------------------------------------------------------------------------

// Bulk is the one payout endpoint that is switched OFF out of the box, and this is
// the test that holds that line.
//
// It builds the app with the config a real server gets when nobody sets
// BULK_PAYOUTS_ENABLED (the zero value), and proves the refusal is complete: 503,
// a message that says why and what to do instead, no Chapa call at all (not even
// the bank list or the balance), and nothing written to the payout store. A batch
// that a switched-off server cannot send is a batch that cannot go out at 100x.
func TestPayouts_Bulk_IsDisabledByDefault(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _, payouts := newTestAppWithStores(t, fake.ServeHTTP)

	// What a server started with no BULK_PAYOUTS_ENABLED has.
	app.cfg.BulkPayoutsEnabled = false

	before := payouts.Count()

	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_bulk1"},
		{"amount":1000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"telebirr","reference":"po_bulk2"}
	]}`

	rec := postBulkPayout(app, body)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body: %s)", rec.Code, rec.Body)
	}

	// The message has to be actionable, not just a status code: it says the batch
	// would be 100x and names the endpoint that does work.
	msg := rec.Body.String()
	if !strings.Contains(msg, "bulk payouts are temporarily disabled") {
		t.Fatalf("error = %q, want it to say bulk payouts are disabled", msg)
	}
	if !strings.Contains(msg, "100x") || !strings.Contains(msg, "POST /payouts") {
		t.Fatalf("error = %q, want the 100x reason and the POST /payouts workaround", msg)
	}

	// Not one call to Chapa: the refusal happens before anything is fetched, so a
	// disabled server cannot even reveal the account's balance or bank list.
	for _, route := range []string{"POST /payouts/bulk", "GET /payouts/banks", "GET /balances"} {
		if fake.called(route) {
			t.Fatalf("%s was called even though bulk is disabled", route)
		}
	}

	// And nothing was saved: no pending row to reconcile, no spent reference.
	if after := payouts.Count(); after != before {
		t.Fatalf("payout count = %d after a refused batch, want %d", after, before)
	}
	if _, ok := payoutStored(t, payouts, "po_bulk1"); ok {
		t.Fatal("po_bulk1 was saved by a refused batch")
	}
}

// The wire format of a bulk item, asserted as BYTES rather than through our own
// structs: both v2 payout endpoints are documented as taking integer CENTS
// (docs.chapa.global/docs/v2/payouts/payout and .../payouts/bulk-payout), so 1000
// cents (10.00 ETB) must leave as the number 1000 - not 10, not "10.00" and not
// 100000.
//
// This is the regression test for the 100x finding: we cannot fix what Chapa does
// with the number, but we can pin what we send, so the day bulk is switched back on
// nobody has to guess whether some conversion crept into our side.
func TestPayouts_Bulk_SendsAmountsInCents(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake) // bulk enabled by the shared test config

	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_bulk1"},
		{"amount":2500,"account_name":"Sara","account_number":"1000987654321","bank_slug":"telebirr","reference":"po_bulk2"}
	]}`

	if rec := postBulkPayout(app, body); rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}

	// json.RawMessage keeps the literal JSON token, which is the point: a string
	// "10.00" or a float 10.0 would not look like 1000 here.
	var sent struct {
		Currency string `json:"currency"`
		Items    []struct {
			Amount            json.RawMessage `json:"amount"`
			Currency          string          `json:"currency"`
			MerchantReference string          `json:"merchant_reference"`
		} `json:"items"`
	}
	raw := fake.bodyFor("/payouts/bulk")
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("decode the outgoing bulk body %s: %v", raw, err)
	}
	if len(sent.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(sent.Items))
	}

	want := []string{"1000", "2500"}
	for i, item := range sent.Items {
		if got := string(item.Amount); got != want[i] {
			t.Fatalf("items[%d].amount = %s, want %s (integer cents, exactly as recorded)",
				i, got, want[i])
		}
		if item.Currency != "ETB" {
			t.Fatalf("items[%d].currency = %q, want ETB", i, item.Currency)
		}
	}
	if sent.Currency != "ETB" {
		t.Fatalf("top-level currency = %q, want ETB", sent.Currency)
	}

	// The single-payout body is built from the same cents and must agree, or the
	// two endpoints would be reading different numbers off the same record.
	single := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_single_cents"}`)
	if single.Code != http.StatusCreated {
		t.Fatalf("single payout status = %d, want 201 (body: %s)", single.Code, single.Body)
	}
	var singleBody struct {
		Amount json.RawMessage `json:"amount"`
	}
	if err := json.Unmarshal(fake.bodyFor("/payouts"), &singleBody); err != nil {
		t.Fatalf("decode the outgoing single body: %v", err)
	}
	if got := string(singleBody.Amount); got != "1000" {
		t.Fatalf("single payout amount = %s, want 1000 (the same cents the batch sends)", got)
	}
}

func TestPayouts_Bulk_InvalidLineSendsNothing(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)

	body := `{"title":"December payouts","currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_bulk1"},
		{"amount":1000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"not_a_bank","reference":"po_bulk2"}
	]}`

	rec := postBulkPayout(app, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}

	// The batch is all-or-nothing: one bad line means nothing is sent and
	// nothing is saved.
	if fake.called("POST /payouts/bulk") {
		t.Fatal("a batch with an invalid line reached Chapa")
	}
	if _, ok := payoutStored(t, payouts, "po_bulk1"); ok {
		t.Fatal("po_bulk1 was saved even though the batch failed")
	}
}

func TestPayouts_Bulk_RejectsTotalAboveAvailableBalance(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	// 20100 available, so 20000 + 200 is too much.
	body := `{"currency":"ETB","payouts":[
		{"amount":20000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_bulk1"},
		{"amount":200,"account_name":"Sara","account_number":"1000987654321","bank_slug":"cbe_bank","reference":"po_bulk2"}
	]}`

	rec := postBulkPayout(app, body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payouts/bulk") {
		t.Fatal("an over-balance batch reached Chapa")
	}
}

func TestPayouts_Bulk_SavesEveryLinePending(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts/bulk", func(w http.ResponseWriter, r *http.Request) {
		chapaCreated(w, map[string]any{"batch_reference": "BATCH-1"})
	})
	app, payouts := newPayoutApp(t, fake)

	body := `{"title":"December payouts","currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_bulk1"},
		{"amount":2000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"telebirr","reference":"po_bulk2"}
	]}`

	rec := postBulkPayout(app, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}

	for _, ref := range []string{"po_bulk1", "po_bulk2"} {
		got, ok := payoutStored(t, payouts, ref)
		if !ok {
			t.Fatalf("%s was not saved", ref)
		}
		if got.Status != StatusPending {
			t.Fatalf("%s status = %q, want %q", ref, got.Status, StatusPending)
		}
	}

	// The wire format Chapa v2 expects: an "items" array plus a top-level
	// "currency" the items inherit, with each destination nested in "account".
	// There is no "title" and no "bulk_data" in the v2 body.
	raw := fake.bodyFor("/payouts/bulk")
	var sent struct {
		Title    string `json:"title"`
		Currency string `json:"currency"`
		Items    []struct {
			MerchantReference string `json:"merchant_reference"`
			Account           struct {
				BankSlug      string `json:"bank_slug"`
				AccountNumber string `json:"account_number"`
			} `json:"account"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatalf("decode the batch we sent: %v", err)
	}
	if sent.Currency != "ETB" || len(sent.Items) != 2 {
		t.Fatalf("sent %+v, want top-level currency=ETB and 2 items", sent)
	}
	if sent.Items[1].Account.BankSlug != "telebirr" || sent.Items[1].MerchantReference != "po_bulk2" {
		t.Fatalf("second item = %+v", sent.Items[1])
	}
	if sent.Items[0].Account.AccountNumber != "1000123456789" {
		t.Fatalf("first item account = %+v, want the account number we were given", sent.Items[0].Account)
	}
	if sent.Title != "" {
		t.Fatalf("title was forwarded to Chapa as %q; v2 has no title field", sent.Title)
	}

	var flat map[string]json.RawMessage
	if err := json.Unmarshal(raw, &flat); err != nil {
		t.Fatalf("decode the batch we sent: %v", err)
	}
	if _, present := flat["bulk_data"]; present {
		t.Fatal("body still uses the old \"bulk_data\" array; v2 expects \"items\"")
	}
}

// ---------------------------------------------------------------------------
// Payout webhooks
// ---------------------------------------------------------------------------

func TestWebhook_PayoutSuccess_MarksPaid(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := payoutWebhookBody("payout.success", "po_test", "1000123456789")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPaid {
		t.Fatalf("status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestWebhook_PayoutSuccess_Twice_ChangesNothing(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := payoutWebhookBody("payout.success", "po_test", "1000123456789")
	sig := signPayload("test-secret", body)

	if rec := postWebhook(app, body, sig); rec.Code != http.StatusOK {
		t.Fatalf("first call status = %d, want 200", rec.Code)
	}

	second := postWebhook(app, body, sig)
	if second.Code != http.StatusOK {
		t.Fatalf("second call status = %d, want 200", second.Code)
	}

	var resp map[string]any
	if err := json.Unmarshal(second.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["changed"] != false {
		t.Fatalf("second call changed = %v, want false", resp["changed"])
	}
}

func TestWebhook_PayoutFailed_MarksFailed(t *testing.T) {
	fake := newPayoutFake("FAILED", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := payoutWebhookBody("payout.failed", "po_test", "1000123456789")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
	}
}

// A late, out-of-order failure must never un-pay a payout that already left.
func TestWebhook_PayoutFailure_AfterPaid_StaysPaid(t *testing.T) {
	fake := newPayoutFake("FAILED", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	if _, err := payouts.SetStatus("po_test", StatusPaid); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}

	body := payoutWebhookBody("payout.failed", "po_test", "1000123456789")
	postWebhook(app, body, signPayload("test-secret", body))

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPaid {
		t.Fatalf("status = %q, want %q (paid is final)", got.Status, StatusPaid)
	}
}

func TestWebhook_PayoutAccountMismatch_Rejected(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := payoutWebhookBody("payout.success", "po_test", "9999999999")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q", got.Status, StatusPending)
	}
}

// The webhook path applies the same rule as verify (both go through Chapa's verify
// answer, so they cannot disagree about what Chapa said): a mismatched amount blocks
// "paid", and Chapa's own terminal status still closes the row.
func TestWebhook_PayoutAmountMismatch_100x(t *testing.T) {
	t.Run("chapa says SUCCESS: 409, stays pending", func(t *testing.T) {
		fake := newPayoutFake("SUCCESS", 100000)
		app, payouts := newPayoutApp(t, fake)
		seedPayout(t, payouts, "po_bulk1", 1000)

		body := payoutWebhookBody("payout.success", "po_bulk1", "1000123456789")
		rec := postWebhook(app, body, signPayload("test-secret", body))

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
		}
		if got, _ := payouts.Get("po_bulk1"); got.Status != StatusPending {
			t.Fatalf("status = %q, want %q", got.Status, StatusPending)
		}
	})

	t.Run("chapa says CANCELLED: closes as failed with both amounts recorded", func(t *testing.T) {
		fake := newPayoutFake("CANCELLED", 100000)
		app, payouts := newPayoutApp(t, fake)
		seedPayout(t, payouts, "po_bulk1", 1000)

		body := payoutWebhookBody("payout.cancelled", "po_bulk1", "1000123456789")
		rec := postWebhook(app, body, signPayload("test-secret", body))

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
		}

		got, _ := payouts.Get("po_bulk1")
		if got.Status != StatusFailed {
			t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
		}
		for _, want := range []string{"CANCELLED", "100000", "1000"} {
			if !strings.Contains(got.FailureReason, want) {
				t.Fatalf("failure_reason = %q, want it to mention %q", got.FailureReason, want)
			}
		}
	})
}

func TestWebhook_PayoutUnknownReference_NotFound(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)

	body := payoutWebhookBody("payout.success", "po_nope", "1000123456789")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestWebhook_PayoutVerifyFails_StaysPendingAndRetries(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handlePrefix("/payouts/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := payoutWebhookBody("payout.success", "po_test", "1000123456789")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	// 502 asks Chapa to deliver the webhook again later.
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q", got.Status, StatusPending)
	}
}

func TestWebhook_PayoutBadSignature_Returns401(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := payoutWebhookBody("payout.success", "po_test", "1000123456789")
	rec := postWebhook(app, body, "deadbeef")

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q (an unsigned webhook must change nothing)", got.Status, StatusPending)
	}
}

// This server is test-mode only, so a genuinely live event must be refused.
func TestWebhook_LiveMode_Rejected(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	seedPayout(t, payouts, "po_test", 1000)

	body := []byte(`{"webhook_type":"payout","event":"payout.success","status":"success","mode":"live","merchant_reference":"po_test"}`)
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := payouts.Get("po_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q", got.Status, StatusPending)
	}
}

// ---------------------------------------------------------------------------
// Routing
// ---------------------------------------------------------------------------

// A duplicate or conflicting pattern makes http.ServeMux panic at startup, and
// there are now 14 routes, so it is worth checking that they all still register
// and resolve to the handler we meant.
func TestRoutes_RegisterWithoutConflicts(t *testing.T) {
	app, _, _ := newTestAppWithStores(t, newPayoutFake("SUCCESS", 1000).ServeHTTP)

	mux := http.NewServeMux()
	app.registerRoutes(mux) // panics if two patterns conflict

	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/health", "GET /health"},
		{http.MethodPost, "/payments/initialize", "POST /payments/initialize"},
		{http.MethodGet, "/payments/ref_1", "GET /payments/{reference}"},
		{http.MethodPost, "/payments/ref_1/verify", "POST /payments/{reference}/verify"},
		{http.MethodGet, "/charges/methods", "GET /charges/methods"},
		{http.MethodPost, "/charges", "POST /charges"},
		{http.MethodPost, "/charges/ch_1/authorize", "POST /charges/{reference}/authorize"},
		{http.MethodGet, "/banks", "GET /banks"},
		{http.MethodGet, "/balance", "GET /balance"},
		{http.MethodPost, "/payouts/bulk", "POST /payouts/bulk"},
		{http.MethodPost, "/payouts", "POST /payouts"},
		{http.MethodGet, "/payouts/po_1", "GET /payouts/{reference}"},
		{http.MethodPost, "/payouts/po_1/verify", "POST /payouts/{reference}/verify"},
		{http.MethodPost, "/webhooks/chapa", "POST /webhooks/chapa"},
	}

	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.path, nil)
			_, pattern := mux.Handler(req)
			if pattern != c.want {
				t.Errorf("pattern = %q, want %q", pattern, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// P3 / P4 / P6 / P7: per-line limits, the hard cap, and all-or-nothing batches
// ---------------------------------------------------------------------------

// TestBulkPayout_LineOverBankMax_RejectedAndNothingSaved covers P3 + P4: a line
// above the bank's own max fails the batch, nothing is stored, nothing is sent.
func TestBulkPayout_LineOverBankMax_RejectedAndNothingSaved(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 10_000_000 // keep OUR cap out of the way

	// telebirr's max in the fake bank list is 100000 cents; the second line is over.
	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"telebirr","reference":"po_ok"},
		{"amount":100001,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"telebirr","reference":"po_too_big"}
	]}`
	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if got := payouts.Count(); got != 0 {
		t.Fatalf("saved %d rows, want 0: a rejected batch must save nothing", got)
	}
	if fake.called("POST /payouts/bulk") {
		t.Fatal("a batch with an out-of-range line was sent to Chapa")
	}
}

// TestBulkPayout_LineUnderBankMin_Rejected is the mirror image: a bank whose
// minimum is above our global floor of 100 cents.
func TestBulkPayout_LineUnderBankMin_Rejected(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	fake.handle("/payouts/banks", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, []map[string]any{{
			"bank_name": "Test Bank", "bank_slug": "cbe_bank", "type": "bank",
			"min_amount": 500, "max_amount": 1000000, "is_active": true,
		}})
	})
	app, payouts := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 10_000_000

	// 100 is globally valid but below this bank's 500 minimum.
	body := `{"currency":"ETB","payouts":[
		{"amount":100,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_small"}
	]}`
	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if got := payouts.Count(); got != 0 {
		t.Fatalf("saved %d rows, want 0", got)
	}
}

// TestBulkPayout_DuplicateReferenceInsideBatch_SavesNothing: the SAME reference
// twice in one batch must be caught before any row is written (P4).
func TestBulkPayout_DuplicateReferenceInsideBatch_SavesNothing(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 10_000_000

	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_dup"},
		{"amount":1000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"cbe_bank","reference":"po_dup"}
	]}`
	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if got := payouts.Count(); got != 0 {
		t.Fatalf("saved %d rows, want 0", got)
	}
	if fake.called("POST /payouts/bulk") {
		t.Fatal("a batch with a duplicate reference was sent to Chapa")
	}
}

// TestBulkPayout_ExistingReference_SavesNothingButTheOldRow: when the SECOND line
// reuses a reference we already stored, the first (new) line must NOT be left
// behind. Only the pre-existing row survives (P4).
func TestBulkPayout_ExistingReference_SavesNothingButTheOldRow(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 10_000_000
	seedPayout(t, payouts, "po_taken", 1000)

	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_brand_new"},
		{"amount":1000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"cbe_bank","reference":"po_taken"}
	]}`
	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if got := payouts.Count(); got != 1 {
		t.Fatalf("payouts saved = %d, want 1 (only the pre-existing row)", got)
	}
	if _, ok := payoutStored(t, payouts, "po_brand_new"); ok {
		t.Fatal("the first line was written even though the batch was rejected")
	}
	if _, ok := payoutStored(t, payouts, "po_taken"); !ok {
		t.Fatal("the pre-existing row disappeared")
	}
}

// TestBulkPayout_ValidBatch_SavesEveryLine is the happy path: a good batch is
// stored atomically and sent to Chapa exactly once.
func TestBulkPayout_ValidBatch_SavesEveryLine(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)

	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_v1"},
		{"amount":2000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"telebirr","reference":"po_v2"}
	]}`
	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}
	if got := payouts.Count(); got != 2 {
		t.Fatalf("saved %d rows, want 2", got)
	}
	if n := fake.callsTo("POST /payouts/bulk"); n != 1 {
		t.Fatalf("POST /payouts/bulk called %d times, want 1", n)
	}
	if p, ok := payoutStored(t, payouts, "po_v1"); !ok || p.Status != StatusPending {
		t.Fatalf("po_v1 = %+v (ok=%v), want a pending row", p, ok)
	}
}

// TestPayoutCap_SingleOverCap_RejectedNeverSent covers P7 for one payout.
func TestPayoutCap_SingleOverCap_RejectedNeverSent(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 500 // 5.00 ETB

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_cap"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "cap") {
		t.Fatalf("error does not mention the cap: %s", rec.Body)
	}
	if payouts.Count() != 0 {
		t.Fatalf("saved %d rows, want 0", payouts.Count())
	}
	if fake.called("POST /payouts") {
		t.Fatal("an over-cap payout was sent to Chapa")
	}
}

// TestPayoutCap_SingleAtCap_Allowed proves the cap is inclusive.
func TestPayoutCap_SingleAtCap_Allowed(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 1000

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_cap"}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}
}

// TestPayoutCap_BulkTotalOverCap_RejectedNeverSent covers P7 for a batch total:
// each line is fine, but the sum is not.
func TestPayoutCap_BulkTotalOverCap_RejectedNeverSent(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, payouts := newPayoutApp(t, fake)
	app.cfg.MaxPayoutCents = 1500

	body := `{"currency":"ETB","payouts":[
		{"amount":1000,"account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_t1"},
		{"amount":1000,"account_name":"Sara","account_number":"1000987654321","bank_slug":"cbe_bank","reference":"po_t2"}
	]}`
	rec := postBulkPayout(app, body)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if payouts.Count() != 0 {
		t.Fatalf("saved %d rows, want 0", payouts.Count())
	}
	if fake.called("POST /payouts/bulk") {
		t.Fatal("an over-cap batch was sent to Chapa")
	}
}

// TestNewPayoutReference_Has16HexChars spot-checks the added randomness (P6).
func TestNewPayoutReference_Has16HexChars(t *testing.T) {
	ref, err := newPayoutReference()
	if err != nil {
		t.Fatalf("newPayoutReference: %v", err)
	}
	if want := len("po_") + 16; len(ref) != want {
		t.Fatalf("reference %q is %d chars, want %d (8 random bytes)", ref, len(ref), want)
	}
}
