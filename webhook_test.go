package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// newTestApp builds an application whose Chapa client points at a FAKE
// server, so tests never touch the real Chapa API.
func newTestApp(t *testing.T, chapaHandler http.HandlerFunc) (*application, PaymentStore) {
	t.Helper()
	app, store, _ := newTestAppWithStores(t, chapaHandler)
	return app, store
}

// newTestAppWithStores is newTestApp plus the payout store, for the tests that
// exercise payouts. Keeping it separate means the existing payment tests did
// not have to change.
//
// The stores here are the in-memory fakes from memstore_test.go: handler tests
// are about routing, JSON, status codes and validation, and they must not need a
// database. The storage rules themselves are tested against PostgreSQL in
// pg_store_test.go.
func newTestAppWithStores(t *testing.T, chapaHandler http.HandlerFunc) (*application, PaymentStore, PayoutStore) {
	t.Helper()

	fakeChapa := httptest.NewServer(chapaHandler)
	t.Cleanup(fakeChapa.Close) // shut the fake server down when the test ends

	store := newMemPaymentStore()
	payouts := newMemPayoutStore()

	app := &application{
		// A non-empty webhook secret and the default payout cap, so the tests
		// exercise the same shape a real (validated) Config would have.
		//
		// BulkPayoutsEnabled is ON here on purpose, and only here. The SHIPPED
		// default is off - a zero Config refuses POST /payouts/bulk, see
		// bulkPayoutsDisabledMessage and TestPayouts_Bulk_IsDisabledByDefault - but
		// the bulk machinery itself still has to be exercised: the validation, the
		// all-or-nothing insert, the exact body we put on the wire, and what happens
		// to the rows when Chapa answers. Keeping those tests alive is what makes it
		// safe to switch bulk back on once Chapa confirms the amount unit.
		cfg:     Config{ChapaWebhookSecret: "test-secret", MaxPayoutCents: defaultMaxPayoutCents, BulkPayoutsEnabled: true},
		store:   store,
		payouts: payouts,
		chapa: &ChapaClient{
			secretKey: "CHAPA_TEST_fake-for-tests",
			baseURL:   fakeChapa.URL, // <-- point the client at the fake server
			http:      fakeChapa.Client(),
		},
	}
	return app, store, payouts
}

// seed adds one pending payment to the store.
func seed(t *testing.T, store PaymentStore, reference string, amount int64, currency string) {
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
	return fakeVerifyStatus("SUCCESS", amount, currency)
}

// paymentFailedWebhookBody returns a realistic Chapa v2 "payment.failed" body.
// Its amount is a JSON NUMBER on purpose: Chapa is inconsistent about sending a
// string or a number, and neither may make the handler reject the webhook.
func paymentFailedWebhookBody(reference string) []byte {
	return []byte(`{
		"webhook_type": "payment",
		"event": "payment.failed",
		"status": "failed",
		"mode": "test",
		"amount": 10000,
		"currency": "ETB",
		"merchant_reference": "` + reference + `",
		"chapa_reference": "CH123ABC"
	}`)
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
// arrive at the same time, pending -> paid happens exactly once. (The same
// property against PostgreSQL, where the callers are separate connections, is in
// pg_store_test.go.)
func TestStore_MarkPaid_OnlyOnce_Concurrently(t *testing.T) {
	store := newMemPaymentStore()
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

// A payment the customer saw fail must be recorded as failed, not left
// "pending" forever. The body also carries the amount as a JSON number.
func TestWebhook_FailedEvent_MarksFailed(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyStatus("FAILED", 10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := paymentFailedWebhookBody("ref_abc123")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusFailed {
		t.Errorf("payment status = %q, want %q", got.Status, StatusFailed)
	}
}

// Once a payment is paid, a late or out-of-order failure event must not un-pay
// it. This is the difference between a bug and money going missing.
func TestWebhook_LateFailure_DoesNotUnPay(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyStatus("FAILED", 10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	if _, err := store.SetStatus("ref_abc123", StatusPaid); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}

	body := paymentFailedWebhookBody("ref_abc123")
	postWebhook(app, body, signPayload("test-secret", body))

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Errorf("payment status = %q, want %q (paid is final)", got.Status, StatusPaid)
	}
}

// Events we do not handle at all (refunds, ...) must be acknowledged with 200 so
// Chapa stops retrying them, and must change nothing.
//
// Payout events no longer land here: they are reconciled against the payout
// store now, which is covered in payout_webhook_test.go.
func TestWebhook_NonPaymentEvent_Ignored(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	seed(t, store, "ref_abc123", 10000, "ETB")

	body := []byte(`{"webhook_type":"refund","event":"refund.success","merchant_reference":"ref_abc123"}`)
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("payment status = %q, want %q", got.Status, StatusPending)
	}
}

// The service-fee rule must apply on the webhook path too: 100 recorded, Chapa
// reports amount 103 with service_fee 3 -> accept.
func TestWebhook_ServiceFeeOnTop_MarksPaid(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 103, 3, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	body := paymentWebhookBody("ref_abc123")
	rec := postWebhook(app, body, signPayload("test-secret", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPaid {
		t.Errorf("payment status = %q, want %q", got.Status, StatusPaid)
	}
}

// A fee that does not explain the difference must still be refused.
func TestWebhook_FeeDoesNotExplainDifference_IsRejected(t *testing.T) {
	app, store := newTestApp(t, fakeVerifyFull("SUCCESS", 103, 2, "ETB"))
	seed(t, store, "ref_abc123", 100, "ETB")

	body := paymentWebhookBody("ref_abc123")
	if rec := postWebhook(app, body, signPayload("test-secret", body)); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}

	got, _ := store.Get("ref_abc123")
	if got.Status != StatusPending {
		t.Errorf("payment status = %q, want %q", got.Status, StatusPending)
	}
}
