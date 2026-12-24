package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// newTestApp builds an application whose Chapa client points at a FAKE
// server, so tests never touch the real Chapa API.
func newTestApp(t *testing.T, chapaHandler http.HandlerFunc) (*application, *Store) {
	t.Helper()

	fakeChapa := httptest.NewServer(chapaHandler)
	t.Cleanup(fakeChapa.Close) // shut the fake server down when the test ends

	store, err := NewStore(filepath.Join(t.TempDir(), "payments.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	app := &application{
		cfg:   Config{ChapaWebhookSecret: "test-secret"},
		store: store,
		chapa: &ChapaClient{
			secretKey: "CHAPA_TEST_fake-for-tests",
			baseURL:   fakeChapa.URL, // <-- point the client at the fake server
			http:      fakeChapa.Client(),
		},
	}
	return app, store
}

// seed adds one pending payment to the store.
func seed(t *testing.T, store *Store, reference string, amount int64, currency string) {
	t.Helper()
	err := store.Create(&Payment{
		Reference: reference,
		Amount:    amount,
		Currency:  currency,
		Status:    StatusPending,
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// paymentWebhookBody returns a realistic Chapa v2 "payment.success" body.
func paymentWebhookBody(reference string) []byte {
	return []byte(`{
		"webhook_type": "payment",
		"event": "payment.success",
		"status": "success",
		"mode": "test",
		"amount": "10000",
		"currency": "ETB",
		"merchant_reference": "` + reference + `",
		"chapa_reference": "CH123ABC"
	}`)
}

// fakeVerify returns a Chapa-style verify response. The amount/currency let a
// test simulate a mismatch.
func fakeVerify(amount int64, currency string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "success",
			"message": "Payment details",
			"data": map[string]any{
				"status":   "SUCCESS",
				"amount":   amount,
				"currency": currency,
			},
		})
	}
}

// postWebhook sends a signed webhook through the real handler.
func postWebhook(app *application, body []byte, signature string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/chapa", bytes.NewReader(body))
	if signature != "" {
		req.Header.Set("x-chapa-signature", signature)
	}
	rec := httptest.NewRecorder()
	app.handleChapaWebhook(rec, req)
	return rec
}

func TestWebhook_ValidSignature_MarksPaid(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentWebhookBody("ref_abc123")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Fatalf("payment status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestWebhook_BadSignature_Returns401(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentWebhookBody("ref_abc123")
	rec := postWebhook(app, body, "deadbeef") // wrong signature

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Fatalf("payment status = %q, want %q (must not change on bad signature)", got.Status, StatusPending)
	}
}

func TestWebhook_MissingSignature_Returns401(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentWebhookBody("ref_abc123")
	rec := postWebhook(app, body, "") // no signature header at all

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestWebhook_Duplicate_ChangesNothing(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentWebhookBody("ref_abc123")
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

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Fatalf("payment status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestWebhook_VerifyFails_ReturnsErrorAndStaysPending(t *testing.T) {
	// Fake Chapa verify endpoint that returns HTTP 500.
	app, store := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentWebhookBody("ref_abc123")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (so Chapa retries)", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Fatalf("payment status = %q, want %q", got.Status, StatusPending)
	}
}

func TestWebhook_AmountMismatch_DoesNotMarkPaid(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(999, "ETB")) // wrong amount
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentWebhookBody("ref_abc123")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Fatalf("payment status = %q, want %q", got.Status, StatusPending)
	}
}

// TestStore_MarkPaid_OnlyOnce_Concurrently proves that even if many webhooks
// arrive at the same time, pending -> paid happens exactly once.
func TestStore_MarkPaid_OnlyOnce_Concurrently(t *testing.T) {
	store, err := NewStore(filepath.Join(t.TempDir(), "payments.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	seed(t, store, "ref_race", 10000, "ETB")

	const goroutines = 50
	var changedCount int64
	var wg sync.WaitGroup

	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			changed, err := store.MarkPaid("ref_race")
			if err != nil {
				t.Errorf("MarkPaid: %v", err)
				return
			}
			if changed {
				atomic.AddInt64(&changedCount, 1)
			}
		}()
	}
	wg.Wait()

	if changedCount != 1 {
		t.Fatalf("changed count = %d, want exactly 1", changedCount)
	}
}
