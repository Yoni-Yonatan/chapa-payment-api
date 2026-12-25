package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// fakeVerifyStatus returns a Chapa-style verify response carrying an arbitrary
// v2 status, so a test can simulate SUCCESS, PENDING, FAILED, CANCELLED, ...
func fakeVerifyStatus(status string, amount int64, currency string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "success",
			"message": "Payment verification result",
			"data": map[string]any{
				"status":   status,
				"amount":   amount,
				"currency": currency,
			},
		})
	}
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
