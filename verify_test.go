package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// fakeVerifyFull returns a Chapa-style verify response with an explicit service
// fee, so tests can simulate Chapa adding its fee ON TOP of the amount asked
// for (recorded 100 -> amount 103, service_fee 3).
func fakeVerifyFull(status string, amount, serviceFee int64, currency string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "success",
			"message": "Payment verification result",
			"data": map[string]any{
				"status":      status,
				"amount":      amount,
				"service_fee": serviceFee,
				"currency":    currency,
			},
		})
	}
}

// fakeVerifyStatus is fakeVerifyFull with no service fee.
func fakeVerifyStatus(status string, amount int64, currency string) http.HandlerFunc {
	return fakeVerifyFull(status, amount, 0, currency)
}

// postVerify calls the reconcile handler the way the router would.
func postVerify(app *application, reference string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/payments/"+reference+"/verify", nil)
	req.SetPathValue("reference", reference)
	rec := httptest.NewRecorder()
	app.handleVerifyPayment(rec, req)
	return rec
}

func TestLocalStatusFromChapa(t *testing.T) {
	cases := []struct {
		chapa string
		want  string
	}{
		{"SUCCESS", StatusPaid},
		{"success", StatusPaid},   // tolerate lower case
		{" SUCCESS ", StatusPaid}, // tolerate padding

		{"PENDING", StatusPending},
		{"AUTH_NEEDED", StatusPending}, // customer has not authorised yet
		{"INCOMPLETE", StatusPending},  // may still complete

		{"FAILED", StatusFailed},
		{"CANCELLED", StatusFailed},
		{"BLOCKED", StatusFailed},

		// v1 returned this compound value; v2 should not, but we must never
		// mistake it for a success.
		{"failed/cancelled", StatusFailed},

		// Unknown values must never be treated as paid or as failed.
		{"", StatusPending},
		{"SOMETHING_NEW", StatusPending},
	}

	for _, c := range cases {
		if got := localStatusFromChapa(c.chapa); got != c.want {
			t.Errorf("localStatusFromChapa(%q) = %q, want %q", c.chapa, got, c.want)
		}
	}
}

func TestVerify_PendingBecomesPaid(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyStatus("SUCCESS", 10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	rec := postVerify(app, "ref_abc123")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	var resp verifyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Status != StatusPaid {
		t.Errorf("response status = %q, want %q", resp.Status, StatusPaid)
	}
	if resp.ChapaStatus != "SUCCESS" {
		t.Errorf("chapa_status = %q, want SUCCESS", resp.ChapaStatus)
	}
	if !resp.Changed {
		t.Error("changed = false, want true on the first reconcile")
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestVerify_FailedIsRecorded(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyStatus("FAILED", 10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusFailed {
		t.Errorf("stored status = %q, want %q", got.Status, StatusFailed)
	}
}

func TestVerify_StillPending_StaysPending(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyStatus("PENDING", 10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp verifyResponse
	_ = json.Unmarshal(postVerify(app, "ref_abc123").Body.Bytes(), &resp)
	if resp.Changed {
		t.Error("changed = true, want false when the status is already correct")
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPending)
	}
}

func TestVerify_UnknownReference_Returns404_WithoutCallingChapa(t *testing.T) {
	called := false
	app, _ := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
	})

	rec := postVerify(app, "ref_nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if called {
		t.Error("Chapa was called for an unknown reference; it must not be")
	}
}

func TestVerify_AmountMismatch_DoesNotChangeStatus(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyStatus("SUCCESS", 999, "ETB")) // wrong amount
	seed(t, store, "ref_abc123", 10000, "ETB")

	rec := postVerify(app, "ref_abc123")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("stored status = %q, want %q (must not change on mismatch)", got.Status, StatusPending)
	}
}

func TestVerify_ChapaError_Returns502(t *testing.T) {
	app, store := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	seed(t, store, "ref_abc123", 10000, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPending)
	}
}

// TestSetStatus_PaidIsFinal is the important safety property: once a payment is
// paid, a late or out-of-order failure event must not un-pay it.
func TestSetStatus_PaidIsFinal(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "payments.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	seed(t, store, "ref_abc123", 10000, "ETB")

	if changed, err := store.SetStatus("ref_abc123", StatusPaid); err != nil || !changed {
		t.Fatalf("SetStatus(paid) = changed %v, err %v; want true, nil", changed, err)
	}

	changed, err := store.SetStatus("ref_abc123", StatusFailed)
	if err != nil {
		t.Fatalf("SetStatus(failed): %v", err)
	}
	if changed {
		t.Error("changed = true; a paid payment must never be downgraded")
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestSetStatus_UnknownReference_Errors(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "payments.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := store.SetStatus("ref_nope", StatusPaid); err == nil {
		t.Error("expected an error for an unknown reference")
	}
}

// --- the service-fee rule -------------------------------------------------

// Chapa can add its service fee on top of the amount requested, so the verified
// amount may be larger than our record. Exactly two shapes may be accepted:
// an exact match, or amount - service_fee == recorded.
func TestAmountMatches(t *testing.T) {
	cases := []struct {
		name     string
		recorded int64
		amount   int64
		fee      int64
		want     bool
	}{
		{name: "exact match, no fee", recorded: 100, amount: 100, fee: 0, want: true},
		{name: "fee added on top", recorded: 100, amount: 103, fee: 3, want: true},
		{name: "fee added on top, large", recorded: 10000, amount: 10250, fee: 250, want: true},
		{name: "exact match even though a fee is reported", recorded: 100, amount: 100, fee: 3, want: true},
		{name: "real world 100.00 -> 103.00", recorded: 10000, amount: 10300, fee: 300, want: true},

		{name: "fee does not explain the difference", recorded: 100, amount: 103, fee: 0, want: false},
		{name: "wrong fee", recorded: 100, amount: 103, fee: 2, want: false},
		{name: "overpaid", recorded: 100, amount: 150, fee: 0, want: false},
		{name: "overpaid even with a fee", recorded: 100, amount: 150, fee: 3, want: false},
		{name: "underpaid", recorded: 100, amount: 97, fee: 0, want: false},
		{name: "doubled", recorded: 100, amount: 200, fee: 0, want: false},
		{name: "zero recorded", recorded: 0, amount: 100, fee: 0, want: false},

		// A negative fee is corrupt data and must never be used to explain a
		// shortfall: 97 - (-3) == 100 would otherwise look like a match.
		{name: "negative fee hides a shortfall", recorded: 100, amount: 97, fee: -3, want: false},
		{name: "negative fee with an exact amount", recorded: 100, amount: 100, fee: -3, want: false},
		{name: "negative fee, large", recorded: 10000, amount: 1, fee: -9999, want: false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := amountMatches(c.recorded, verifyResult{Amount: c.amount, ServiceFee: c.fee})
			if got != c.want {
				t.Errorf("amountMatches(recorded=%d, amount=%d, service_fee=%d) = %v, want %v",
					c.recorded, c.amount, c.fee, got, c.want)
			}
		})
	}
}

// The exact case that was reported: 100 recorded, Chapa returns 103 with a
// service fee of 3. This must be ACCEPTED.
func TestVerify_ServiceFeeOnTop_IsAccepted(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 103, 3, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	rec := postVerify(app, "ref_abc123")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPaid)
	}
}

// The amount check must still bite: 103 - 2 = 101, which is not 100.
func TestVerify_FeeDoesNotExplainDifference_IsRejected(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 103, 2, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPending)
	}
}

func TestVerify_Overpaid_IsRejected(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 150, 3, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
}

// A fee must never be able to make a SMALLER amount look correct.
func TestVerify_Underpaid_IsRejected(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 97, 0, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
}

// A negative service fee is corrupt data. Left alone it would satisfy
// 97 - (-3) == 100 and turn a short payment into a settled one, so it is
// refused outright.
func TestVerify_NegativeServiceFee_IsRejected(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 97, -3, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	rec := postVerify(app, "ref_abc123")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPending)
	}
}

// The currency check must survive the amount fix: the right amount in the wrong
// currency is still a mismatch.
func TestVerify_CurrencyMismatch_IsRejected(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 103, 3, "USD"))
	seed(t, store, "ref_abc123", 100, "ETB")

	if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("stored status = %q, want %q", got.Status, StatusPending)
	}
}

// The SUCCESS rule must survive too: an amount that matches perfectly is still
// not a payment when Chapa has not said SUCCESS.
func TestVerify_NonSuccessStatus_IsNeverPaid(t *testing.T) {
	for _, status := range []string{"PENDING", "AUTH_NEEDED", "INCOMPLETE", "FAILED", "CANCELLED"} {
		t.Run(status, func(t *testing.T) {
			app, store := newTestApp(t, fakeVerifyFull(status, 103, 3, "ETB"))
			seed(t, store, "ref_abc123", 100, "ETB")

			// It is recorded, just not as paid.
			if rec := postVerify(app, "ref_abc123"); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}

			got, _ := store.Get("ref_abc123")
			if got.Status == StatusPaid {
				t.Errorf("chapa status %q must never mark a payment as paid", status)
			}
		})
	}
}
