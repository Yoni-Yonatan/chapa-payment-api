package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// testMethods is the method list the fake returns. "card" is present but cannot
// process a direct charge, which is exactly the case we must refuse.
func testMethods() []map[string]any {
	return []map[string]any{
		{
			"name": "Telebirr", "slug": "telebirr", "is_mobile_money": true,
			"can_process_payments": true, "can_process_direct_charge": true,
		},
		{
			"name": "M-Pesa", "slug": "mpesa", "is_mobile_money": true,
			"can_process_payments": true, "can_process_direct_charge": true,
		},
		{
			"name": "Card", "slug": "card", "is_mobile_money": false,
			"can_process_payments": true, "can_process_direct_charge": false,
		},
	}
}

// newChargeFake returns a fake Chapa preloaded with the direct-charge endpoints.
func newChargeFake(verifyStatus string, verifyAmount int64) *chapaFake {
	f := newChapaFake()

	f.handle("/payments/methods", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, testMethods())
	})

	f.handle("/payments/direct", func(w http.ResponseWriter, r *http.Request) {
		// Chapa accepted the charge and pushed a prompt: it is PENDING, and the
		// customer still has to authorize it.
		chapaCreated(w, map[string]any{
			"auth_type":       "USSD",
			"chapa_reference": "CH-CHARGE-1",
			"payment_status":  "PENDING",
			"request_id":      "REQ-1",
			"expires_at":      "2026-12-25T18:00:00Z",
		})
	})

	f.handle("/payments/direct/validate", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, map[string]any{
			"status":             verifyStatus,
			"amount":             verifyAmount,
			"currency":           "ETB",
			"merchant_reference": "ch_test",
			"chapa_reference":    "CH-CHARGE-1",
			"payment_method":     "telebirr",
		})
	})

	// Anything else under /payments/ is the verify call.
	f.handlePrefix("/payments/", func(w http.ResponseWriter, r *http.Request) {
		chapaOK(w, map[string]any{
			"status":             verifyStatus,
			"amount":             verifyAmount,
			"service_fee":        0,
			"currency":           "ETB",
			"merchant_reference": "ch_test",
			"chapa_reference":    "CH-CHARGE-1",
			"payment_method":     "telebirr",
		})
	})

	return f
}

func postCharge(app *application, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/charges", strings.NewReader(body))
	rec := httptest.NewRecorder()
	app.handleCreateCharge(rec, req)
	return rec
}

func postChargeWithQueryType(app *application, method, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/charges?type="+method, strings.NewReader(body))
	rec := httptest.NewRecorder()
	app.handleCreateCharge(rec, req)
	return rec
}

func authorizeCharge(app *application, reference, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/charges/"+reference+"/authorize", strings.NewReader(body))
	req.SetPathValue("reference", reference)
	rec := httptest.NewRecorder()
	app.handleAuthorizeCharge(rec, req)
	return rec
}

// ---------------------------------------------------------------------------
// GET /charges/methods
// ---------------------------------------------------------------------------

func TestCharges_ListMethods_HidesMethodsThatCannotDirectCharge(t *testing.T) {
	app, _, _ := newTestAppWithStores(t, newChargeFake("SUCCESS", 1000).ServeHTTP)

	req := httptest.NewRequest(http.MethodGet, "/charges/methods", nil)
	rec := httptest.NewRecorder()
	app.handleListMethods(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp struct {
		Methods []PaymentMethod `json:"methods"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Methods) != 2 {
		t.Fatalf("got %d methods, want 2 (card cannot direct charge): %s", len(resp.Methods), rec.Body)
	}
	for _, m := range resp.Methods {
		if m.Slug == "card" {
			t.Fatal("a method that cannot process a direct charge was returned")
		}
	}
}

// ---------------------------------------------------------------------------
// POST /charges
// ---------------------------------------------------------------------------

func TestCharges_UnknownMethod_RejectedWithoutCallingChapa(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	rec := postCharge(app, `{"type":"ebirr","amount":1000,"currency":"ETB","mobile":"0911223344"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payments/direct") {
		t.Fatal("an unknown method reached Chapa")
	}
	if !strings.Contains(rec.Body.String(), "telebirr") {
		t.Fatalf("the error should name the enabled methods, got: %s", rec.Body)
	}
	_ = store
}

func TestCharges_MethodThatCannotDirectCharge_Rejected(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, _, _ := newTestAppWithStores(t, fake.ServeHTTP)

	rec := postCharge(app, `{"type":"card","amount":1000,"currency":"ETB","mobile":"0911223344"}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payments/direct") {
		t.Fatal("a non-direct-charge method reached Chapa")
	}
}

func TestCharges_Create_SavesPendingWithAFreshReference(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	// No reference on purpose: the server must invent one for this attempt.
	rec := postCharge(app, `{"type":"telebirr","amount":1000,"currency":"ETB","mobile":"0911223344","email":"abebe@example.com"}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}

	var resp chargeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !strings.HasPrefix(resp.Reference, "ch_") {
		t.Fatalf("reference = %q, want a ch_ prefix", resp.Reference)
	}
	if len(resp.Reference) > maxReferenceChars {
		t.Fatalf("reference %q is longer than Chapa's %d character limit", resp.Reference, maxReferenceChars)
	}
	if resp.Status != StatusPending {
		t.Fatalf("status = %q, want %q", resp.Status, StatusPending)
	}
	if resp.ChapaReference != "CH-CHARGE-1" {
		t.Fatalf("chapa_reference = %q, want %q", resp.ChapaReference, "CH-CHARGE-1")
	}
	if resp.AuthType != "USSD" {
		t.Fatalf("auth_type = %q, want %q", resp.AuthType, "USSD")
	}
	if !strings.Contains(resp.Next, "/authorize") {
		t.Fatalf("next = %q, want it to point at the authorize step", resp.Next)
	}

	// The attempt is stored as pending, and induce the customer's number so a
	// later webhook or verify can be reconciled.
	got, ok := paymentStored(t, store, resp.Reference)
	if !ok {
		t.Fatal("the charge attempt was not saved")
	}
	if got.Status != StatusPending {
		t.Fatalf("stored status = %q, want %q", got.Status, StatusPending)
	}
	if got.PaymentMethod != "telebirr" || got.CustomerPhone != "0911223344" || got.AuthType != "USSD" {
		t.Fatalf("stored charge = %+v", got)
	}

	if key := fake.keyFor("/payments/direct"); key != resp.Reference {
		t.Fatalf("Idempotency-Key = %q, want %q", key, resp.Reference)
	}
}

// A brand new reference must be used for every attempt, even for the same
// customer and amount, because Chapa rejects a reused reference.
func TestCharges_TwoAttempts_GetDifferentReferences(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, _, _ := newTestAppWithStores(t, fake.ServeHTTP)

	body := `{"type":"telebirr","amount":1000,"currency":"ETB","mobile":"0911223344"}`

	first := postCharge(app, body)
	second := postCharge(app, body)

	var a, b chargeResponse
	if err := json.Unmarshal(first.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode first: %v", err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &b); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if a.Reference == b.Reference {
		t.Fatalf("both attempts used the reference %q; each attempt needs its own", a.Reference)
	}
	if fake.callsTo("POST /payments/direct") != 2 {
		t.Fatalf("POST /payments/direct was called %d times, want 2", fake.callsTo("POST /payments/direct"))
	}
}

func TestCharges_QueryTypeWins(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	rec := postChargeWithQueryType(app, "telebirr", `{"type":"mpesa","amount":1000,"currency":"ETB","mobile":"0911223344"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body: %s)", rec.Code, rec.Body)
	}

	var resp chargeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	got, _ := store.Get(resp.Reference)
	if got.PaymentMethod != "telebirr" {
		t.Fatalf("payment_method = %q, want the ?type= value telebirr", got.PaymentMethod)
	}
}

func TestCharges_DuplicateReference_Returns409AndDoesNotCallChapa(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	if err := store.Create(&Payment{
		Reference: "ch_used", Amount: 1000, Currency: "ETB", Status: StatusPending,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := postCharge(app, `{"type":"telebirr","amount":1000,"currency":"ETB","mobile":"0911223344","reference":"ch_used"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payments/direct") {
		t.Fatal("a duplicate reference reached Chapa")
	}
}

// ---------------------------------------------------------------------------
// POST /charges/{reference}/authorize
// ---------------------------------------------------------------------------

func TestCharges_Authorize_PollsThenVerifiesAndMarksPaid(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	if err := store.Create(&Payment{
		Reference: "ch_test", ChapaReference: "CH-CHARGE-1", Amount: 1000, Currency: "ETB",
		Status: StatusPending, PaymentMethod: "telebirr", AuthType: "USSD", CustomerPhone: "0911223344",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := authorizeCharge(app, "ch_test", `{}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ch_test")
	if got.Status != StatusPaid {
		t.Fatalf("status = %q, want %q", got.Status, StatusPaid)
	}

	// Validate must carry CHAPA's reference and the method, not ours.
	var sent struct {
		Reference     string `json:"reference"`
		PaymentMethod string `json:"payment_method"`
	}
	if err := json.Unmarshal(fake.bodyFor("/payments/direct/validate"), &sent); err != nil {
		t.Fatalf("decode the validate body: %v", err)
	}
	if sent.Reference != "CH-CHARGE-1" || sent.PaymentMethod != "telebirr" {
		t.Fatalf("validate sent %+v, want reference=CH-CHARGE-1 payment_method=telebirr", sent)
	}

	// And we must have verified server-side before recording success.
	if !fake.called("GET /payments/ch_test/verify") {
		t.Fatal("the charge was never verified; validate alone is not proof of payment")
	}
}

// The OTP is passed straight through to Chapa and must never be stored.
func TestCharges_Authorize_DoesNotStoreTheOTP(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	if err := store.Create(&Payment{
		Reference: "ch_test", ChapaReference: "CH-CHARGE-1", Amount: 1000, Currency: "ETB",
		Status: StatusPending, PaymentMethod: "telebirr", AuthType: "OTP", CustomerPhone: "0911223344",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if rec := authorizeCharge(app, "ch_test", `{"otp":"123456"}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	var sent struct {
		OTP string `json:"otp"`
	}
	if err := json.Unmarshal(fake.bodyFor("/payments/direct/validate"), &sent); err != nil {
		t.Fatalf("decode the validate body: %v", err)
	}
	if sent.OTP != "123456" {
		t.Fatalf("otp sent = %q, want %q", sent.OTP, "123456")
	}

	got, _ := store.Get("ch_test")
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal stored charge: %v", err)
	}
	if strings.Contains(string(raw), "123456") {
		t.Fatal("the OTP was written into the stored record; it must never be persisted")
	}
}

func TestCharges_Authorize_AmountMismatch_StaysPending(t *testing.T) {
	fake := newChargeFake("SUCCESS", 9999)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	if err := store.Create(&Payment{
		Reference: "ch_test", ChapaReference: "CH-CHARGE-1", Amount: 1000, Currency: "ETB",
		Status: StatusPending, PaymentMethod: "telebirr", AuthType: "USSD",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := authorizeCharge(app, "ch_test", `{}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ch_test")
	if got.Status != StatusPending {
		t.Fatalf("status = %q, want %q", got.Status, StatusPending)
	}
}

func TestCharges_Authorize_UnknownReference_NotFound(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, _, _ := newTestAppWithStores(t, fake.ServeHTTP)

	rec := authorizeCharge(app, "ch_nope", `{}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if fake.called("POST /payments/direct/validate") {
		t.Fatal("we called Chapa for a charge we never recorded")
	}
}

// A reference created by the hosted-checkout flow must not be authorizable as a
// direct charge: it has no Chapa reference and no method.
func TestCharges_Authorize_HostedCheckoutReference_Conflict(t *testing.T) {
	fake := newChargeFake("SUCCESS", 1000)
	app, store, _ := newTestAppWithStores(t, fake.ServeHTTP)

	if err := store.Create(&Payment{
		Reference: "ref_hosted", Amount: 1000, Currency: "ETB", Status: StatusPending,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := authorizeCharge(app, "ref_hosted", `{}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}
	if fake.called("POST /payments/direct/validate") {
		t.Fatal("a hosted checkout reference reached the direct-charge validate endpoint")
	}
}
