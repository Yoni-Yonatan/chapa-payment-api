package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ---------------------------------------------------------------------------
// Test database plumbing
// ---------------------------------------------------------------------------
//
// These tests talk to a REAL PostgreSQL, because the whole point of them is that
// the database itself refuses things the old JSON file only refused inside one
// process. They use TEST_DATABASE_URL and nothing else.
//
// They are skipped when TEST_DATABASE_URL is unset, so "go test ./..." still
// works on a machine without PostgreSQL. When it IS set they refuse to run
// against the same database as DATABASE_URL, because they truncate tables.

// testPool connects to TEST_DATABASE_URL, applies migrations and empties the
// two tables, or skips the test when no test database is configured.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	testURL := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if testURL == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping the PostgreSQL tests")
	}
	if sameDatabase(testURL, os.Getenv("DATABASE_URL")) {
		// Not a skip: this is a dangerous misconfiguration and must be loud.
		t.Fatalf("TEST_DATABASE_URL points at the same database as DATABASE_URL; refusing to run destructive tests against it")
	}

	ctx := context.Background()
	pool, err := NewPool(ctx, testURL)
	if err != nil {
		t.Fatalf("could not connect to TEST_DATABASE_URL: %s", ScrubSecrets(err.Error(), testURL))
	}
	t.Cleanup(pool.Close)

	if _, err := RunMigrations(ctx, pool); err != nil {
		t.Fatalf("migrations failed: %s", ScrubSecrets(err.Error(), testURL))
	}
	if _, err := pool.Exec(ctx, `TRUNCATE payments, payouts`); err != nil {
		t.Fatalf("could not empty the test tables: %v", err)
	}
	return pool
}

// sameDatabase reports whether two connection strings point at the same
// host:port/database. It compares the parts, not the raw strings, so
// "...@localhost/db" and "...@127.0.0.1:5432/db" are recognised as the same
// place. An empty string never matches: with no DATABASE_URL configured there is
// nothing to collide with.
func sameDatabase(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Hostname(), ub.Hostname()) &&
		portOrDefault(ua) == portOrDefault(ub) &&
		strings.TrimPrefix(ua.Path, "/") == strings.TrimPrefix(ub.Path, "/")
}

func portOrDefault(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	return "5432"
}

// newPGPayment / newPGPayout build a valid record with sensible timestamps.
func newPGPayment(reference string, amount int64) *Payment {
	now := time.Now().UTC()
	return &Payment{
		Reference: reference,
		Amount:    amount,
		Currency:  "ETB",
		Status:    StatusPending,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func newPGPayout(reference string, amount int64) *Payout {
	now := time.Now().UTC()
	return &Payout{
		Reference:     reference,
		Amount:        amount,
		Currency:      "ETB",
		Status:        StatusPending,
		AccountName:   "Abebe Bikila",
		AccountNumber: "1000123456789",
		BankSlug:      "cbe_bank",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

// ---------------------------------------------------------------------------
// Payments: uniqueness
// ---------------------------------------------------------------------------

// A duplicate reference must be refused by the DATABASE, not only by a Go map
// lookup: that is what makes it hold across restarts and across two servers.
func TestPostgresPayments_DuplicateReference_IsRejected(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayments(pool)
	ctx := context.Background()

	if err := store.Create(newPGPayment("ref_dupe", 10000)); err != nil {
		t.Fatalf("first Create: %v", err)
	}

	err := store.Create(newPGPayment("ref_dupe", 10000))
	if err == nil {
		t.Fatal("a duplicate reference was accepted")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v, want it to say the reference already exists", err)
	}

	// Bypass the store entirely: the raw INSERT must fail too, with PostgreSQL's
	// unique_violation (23505). This is the proof that the constraint lives in
	// the schema.
	_, rawErr := pool.Exec(ctx, insertPaymentSQL(), paymentValues(newPGPayment("ref_dupe", 10000))...)
	if !isUniqueViolation(rawErr) {
		t.Fatalf("raw duplicate INSERT error = %v, want a unique_violation (23505)", rawErr)
	}
}

// ---------------------------------------------------------------------------
// Payments: paid is final, and only one caller may change it
// ---------------------------------------------------------------------------

func TestPostgresPayments_PaidIsFinal(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayments(pool)

	if err := store.Create(newPGPayment("ref_final", 10000)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	changed, err := store.MarkPaid("ref_final")
	if err != nil || !changed {
		t.Fatalf("MarkPaid = changed %v, err %v; want true, nil", changed, err)
	}

	// A late, out-of-order failure event must not un-pay it.
	changed, err = store.SetStatus("ref_final", StatusFailed)
	if err != nil {
		t.Fatalf("SetStatus(failed): %v", err)
	}
	if changed {
		t.Fatal("a paid payment was downgraded to failed")
	}

	got, err := store.Get("ref_final")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPaid {
		t.Fatalf("stored status = %q, want %q", got.Status, StatusPaid)
	}
}

// Two webhook deliveries for the same payment arrive at the same moment. Each
// one runs on its own pooled connection, so this is a genuine race between two
// Postgres transactions - and exactly one of them may report changed=true.
func TestPostgresPayments_TwoConcurrentWebhooks_UpdateOnce(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayments(pool)

	if err := store.Create(newPGPayment("ref_race", 10000)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const deliveries = 20
	var changedCount int64
	var wg sync.WaitGroup

	start := make(chan struct{})
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release them together, to overlap the transactions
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
	close(start)
	wg.Wait()

	if changedCount != 1 {
		t.Fatalf("changed count = %d, want exactly 1", changedCount)
	}

	got, err := store.Get("ref_race")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPaid {
		t.Fatalf("stored status = %q, want %q", got.Status, StatusPaid)
	}
}

// ---------------------------------------------------------------------------
// Payments: the data outlives the process
// ---------------------------------------------------------------------------

func TestPostgresPayments_SurvivesANewConnection(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayments(pool)

	if err := store.Create(newPGPayment("ref_keep", 12345)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A brand-new pool, i.e. a different set of connections: this is the modern
	// equivalent of "restart the server and see whether the payment is still
	// there".
	second, err := NewPool(context.Background(), strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")))
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	defer second.Close()

	got, err := NewPostgresPayments(second).Get("ref_keep")
	if err != nil {
		t.Fatalf("Get on a new connection: %v", err)
	}
	if got.Amount != 12345 || got.Status != StatusPending {
		t.Fatalf("got %+v, want amount 12345 and status pending", got)
	}
}

// ---------------------------------------------------------------------------
// Payouts: uniqueness, paid is final, concurrency
// ---------------------------------------------------------------------------

func TestPostgresPayouts_DuplicateReference_IsRejected(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)
	ctx := context.Background()

	if err := store.Create(newPGPayout("po_dupe", 5000)); err != nil {
		t.Fatalf("first Create: %v", err)
	}

	err := store.Create(newPGPayout("po_dupe", 5000))
	if err == nil {
		t.Fatal("a duplicate payout reference was accepted")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v, want it to say the reference already exists", err)
	}

	// The schema must refuse it on its own, because the reference is also the
	// Idempotency-Key that stops Chapa sending the money twice.
	_, rawErr := pool.Exec(ctx, insertPayoutSQL(1), payoutValues(newPGPayout("po_dupe", 5000))...)
	if !isUniqueViolation(rawErr) {
		t.Fatalf("raw duplicate INSERT error = %v, want a unique_violation (23505)", rawErr)
	}
}

func TestPostgresPayouts_PaidIsFinal(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)

	if err := store.Create(newPGPayout("po_final", 5000)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	first, err := store.MarkPayoutPaid("po_final")
	if err != nil || !first {
		t.Fatalf("MarkPayoutPaid = changed %v, err %v; want true, nil", first, err)
	}
	second, err := store.MarkPayoutPaid("po_final")
	if err != nil {
		t.Fatalf("second MarkPayoutPaid: %v", err)
	}
	if second {
		t.Fatal("a second MarkPayoutPaid reported a change")
	}

	changed, err := store.SetStatus("po_final", StatusFailed)
	if err != nil {
		t.Fatalf("SetStatus(failed): %v", err)
	}
	if changed {
		t.Fatal("a paid payout was moved back to failed")
	}

	got, err := store.Get("po_final")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusPaid {
		t.Fatalf("stored status = %q, want %q", got.Status, StatusPaid)
	}
}

func TestPostgresPayouts_ConcurrentMarkPaid_ChangesOnce(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)

	if err := store.Create(newPGPayout("po_race", 5000)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const deliveries = 20
	var changedCount int64
	var wg sync.WaitGroup

	start := make(chan struct{})
	for i := 0; i < deliveries; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			changed, err := store.MarkPayoutPaid("po_race")
			if err != nil {
				t.Errorf("MarkPayoutPaid: %v", err)
				return
			}
			if changed {
				atomic.AddInt64(&changedCount, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if changedCount != 1 {
		t.Fatalf("changed count = %d, want exactly 1", changedCount)
	}
}

func TestPostgresPayouts_SurvivesANewConnection(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)

	for _, ref := range []string{"po_keep1", "po_keep2"} {
		if err := store.Create(newPGPayout(ref, 1000)); err != nil {
			t.Fatalf("Create %s: %v", ref, err)
		}
	}
	if _, err := store.MarkPayoutPaid("po_keep1"); err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}

	second, err := NewPool(context.Background(), strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")))
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	defer second.Close()

	fresh := NewPostgresPayouts(second)
	got, err := fresh.Get("po_keep1")
	if err != nil {
		t.Fatalf("Get on a new connection: %v", err)
	}
	if got.Status != StatusPaid {
		t.Fatalf("po_keep1 status = %q, want %q", got.Status, StatusPaid)
	}
	if got.AccountNumber != "1000123456789" {
		t.Fatalf("po_keep1 account number = %q", got.AccountNumber)
	}
	if _, err := fresh.Get("po_keep2"); err != nil {
		t.Fatalf("po_keep2 disappeared: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Payouts: recording a certain failure
// ---------------------------------------------------------------------------

// The reason a payout failed is part of the RECORD, not a log line: it has to
// survive in the database, and no later event may rewrite it or walk a paid payout
// back to failed.
func TestPostgresPayouts_MarkFailed_RecordsTheReason(t *testing.T) {
	store := NewPostgresPayouts(testPool(t))

	if err := store.Create(newPGPayout("po_fail", 5000)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const reason = "chapa error (HTTP 400): API transfers are disabled for this business"
	changed, err := store.MarkFailed("po_fail", reason)
	if err != nil || !changed {
		t.Fatalf("MarkFailed = changed %v, err %v; want true, nil", changed, err)
	}

	got, err := store.Get("po_fail")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", got.Status, StatusFailed)
	}
	if got.FailureReason != reason {
		t.Fatalf("failure_reason = %q, want %q", got.FailureReason, reason)
	}

	// A second MarkFailed must not move the row again, and must not overwrite the
	// reason the first one recorded: the reason on a row is the reason for the real
	// transition.
	again, err := store.MarkFailed("po_fail", "a different reason")
	if err != nil {
		t.Fatalf("second MarkFailed: %v", err)
	}
	if again {
		t.Fatal("a second MarkFailed reported a change")
	}
	after, err := store.Get("po_fail")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if after.FailureReason != reason {
		t.Fatalf("failure_reason = %q, want the original %q", after.FailureReason, reason)
	}

	// "paid is final" holds for this path too.
	if err := store.Create(newPGPayout("po_paid_stays_paid", 5000)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := store.MarkPayoutPaid("po_paid_stays_paid"); err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}
	changed, err = store.MarkFailed("po_paid_stays_paid", reason)
	if err != nil {
		t.Fatalf("MarkFailed on a paid payout: %v", err)
	}
	if changed {
		t.Fatal("MarkFailed moved a paid payout")
	}
	paid, err := store.Get("po_paid_stays_paid")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if paid.Status != StatusPaid || paid.FailureReason != "" {
		t.Fatalf("paid payout = %+v, want it untouched", paid)
	}

	// A reference that is not stored is an error, not a silent no-op.
	if _, err := store.MarkFailed("po_missing", reason); err == nil {
		t.Fatal("MarkFailed on an unknown reference reported no error")
	} else if !errors.Is(err, errNotFound) {
		t.Fatalf("err = %v, want it to wrap errNotFound", err)
	}
}

// Chapa refuses a batch as a unit, so its lines are closed as a unit - but only the
// lines that can still move: a delivered one, and a reference that is not ours, are
// both left alone, and the count says so.
func TestPostgresPayouts_MarkFailedAll_ClosesOnlyTheLinesThatMoved(t *testing.T) {
	store := NewPostgresPayouts(testPool(t))

	for _, ref := range []string{"po_bulk_a", "po_bulk_b", "po_bulk_c"} {
		if err := store.Create(newPGPayout(ref, 5000)); err != nil {
			t.Fatalf("Create %s: %v", ref, err)
		}
	}
	if _, err := store.MarkPayoutPaid("po_bulk_b"); err != nil {
		t.Fatalf("MarkPayoutPaid: %v", err)
	}

	const reason = "chapa error (HTTP 400): API transfers are disabled for this business"
	changed, err := store.MarkFailedAll(
		[]string{"po_bulk_a", "po_bulk_b", "po_bulk_c", "po_bulk_missing"}, reason)
	if err != nil {
		t.Fatalf("MarkFailedAll: %v", err)
	}
	if changed != 2 {
		t.Fatalf("changed = %d, want 2 (the paid line and the unknown one must not move)", changed)
	}

	for _, ref := range []string{"po_bulk_a", "po_bulk_c"} {
		got, err := store.Get(ref)
		if err != nil {
			t.Fatalf("Get %s: %v", ref, err)
		}
		if got.Status != StatusFailed || got.FailureReason != reason {
			t.Fatalf("%s = %+v, want failed with the reason on it", ref, got)
		}
	}
	paid, err := store.Get("po_bulk_b")
	if err != nil {
		t.Fatalf("Get po_bulk_b: %v", err)
	}
	if paid.Status != StatusPaid || paid.FailureReason != "" {
		t.Fatalf("po_bulk_b = %+v, want it left paid", paid)
	}

	// Running it again moves nothing: the lines are already failed.
	again, err := store.MarkFailedAll([]string{"po_bulk_a", "po_bulk_c"}, reason)
	if err != nil {
		t.Fatalf("second MarkFailedAll: %v", err)
	}
	if again != 0 {
		t.Fatalf("changed = %d on the second run, want 0", again)
	}
}

// failure_reason is NOT NULL with an empty default, so a row written without one -
// from an older version of this program, or from psql - still reads back as a plain
// empty string and no code has to handle a NULL.
func TestPostgresPayouts_FailureReasonColumn_DefaultsToEmpty(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if _, err := pool.Exec(ctx, `
		INSERT INTO payouts (reference, amount, currency, status, created_at, updated_at)
		VALUES ('po_no_reason', 100, 'ETB', 'pending', now(), now())`); err != nil {
		t.Fatalf("insert a payout without a failure_reason: %v", err)
	}

	var reason string
	var isNull bool
	if err := pool.QueryRow(ctx,
		`SELECT failure_reason, failure_reason IS NULL FROM payouts WHERE reference = 'po_no_reason'`).
		Scan(&reason, &isNull); err != nil {
		t.Fatalf("read failure_reason: %v", err)
	}
	if isNull || reason != "" {
		t.Fatalf("failure_reason = %q (null: %v), want an empty string", reason, isNull)
	}

	got, err := NewPostgresPayouts(pool).Get("po_no_reason")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FailureReason != "" || got.Status != StatusPending {
		t.Fatalf("payout = %+v, want pending with an empty failure_reason", got)
	}
}

// The whole point of the feature, in the shape it actually runs: the real handler,
// the real PostgreSQL store, and a fake Chapa that refuses the way a business
// without the transfers product is refused. (No live Chapa call: the client is
// pointed at an httptest server.)
//
// This is the one test that joins the two halves - the handler tests use an
// in-memory store, and the store tests above call the store directly - so it is what
// proves a refusal really does end up as a failed row with Chapa's text on it.
func TestPostgresPayouts_RefusalFromChapa_ClosesTheRowInTheRealDatabase(t *testing.T) {
	pool := testPool(t)

	fake := transfersDisabledFake()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	app := &application{
		cfg:     Config{ChapaWebhookSecret: "test-secret", MaxPayoutCents: defaultMaxPayoutCents},
		store:   NewPostgresPayments(pool),
		payouts: NewPostgresPayouts(pool),
		chapa: &ChapaClient{
			secretKey: "CHAPA_TEST_fake-for-tests",
			baseURL:   server.URL,
			http:      server.Client(),
		},
	}

	rec := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_pg_refused"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body: %s)", rec.Code, rec.Body)
	}

	// Read it back through a FRESH pool, so the row is really in the database and
	// not something the handler happened to hold in memory.
	fresh, err := NewPool(context.Background(), strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")))
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	defer fresh.Close()

	stored, err := NewPostgresPayouts(fresh).Get("po_pg_refused")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", stored.Status, StatusFailed)
	}
	if !strings.Contains(stored.FailureReason, "API transfers are disabled for this business") {
		t.Fatalf("failure_reason = %q, want Chapa's own message in it", stored.FailureReason)
	}
	if stored.ChapaReference != "" {
		t.Fatalf("chapa_reference = %q, want it empty: nothing was created", stored.ChapaReference)
	}

	// And the reference is spent: the same body again is refused before Chapa is
	// called a second time.
	before := fake.callsTo("POST /payouts")
	again := postPayout(app, `{"amount":1000,"currency":"ETB","account_name":"Abebe","account_number":"1000123456789","bank_slug":"cbe_bank","reference":"po_pg_refused"}`)
	if again.Code != http.StatusConflict {
		t.Fatalf("retry status = %d, want 409 (body: %s)", again.Code, again.Body)
	}
	if now := fake.callsTo("POST /payouts"); now != before {
		t.Fatalf("chapa calls = %d after a retry of a spent reference, want %d", now, before)
	}
}

// The 100x settlement path, against the REAL database: a pending row recorded at
// 1000 cents (what po_run_b1/po_run_b2 look like) that Chapa reports as CANCELLED
// with an amount of 100000 cents. Verify must close the row as failed, with both
// numbers in failure_reason, and it must never be paid - and the row has to be
// really closed, so this reads it back through a fresh pool.
func TestPostgresPayouts_Verify_100xMismatchCancelled_ClosesTheRow(t *testing.T) {
	pool := testPool(t)

	fake := newPayoutFake("CANCELLED", 100000)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	app := &application{
		cfg:     Config{ChapaWebhookSecret: "test-secret", MaxPayoutCents: defaultMaxPayoutCents},
		store:   NewPostgresPayments(pool),
		payouts: NewPostgresPayouts(pool),
		chapa: &ChapaClient{
			secretKey: "CHAPA_TEST_fake-for-tests",
			baseURL:   server.URL,
			http:      server.Client(),
		},
	}

	if err := app.payouts.Create(newPGPayout("po_pg_100x", 1000)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	rec := verifyPayout(app, "po_pg_100x")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}

	fresh, err := NewPool(context.Background(), strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")))
	if err != nil {
		t.Fatalf("second pool: %v", err)
	}
	defer fresh.Close()

	stored, err := NewPostgresPayouts(fresh).Get("po_pg_100x")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if stored.Status != StatusFailed {
		t.Fatalf("status = %q, want %q", stored.Status, StatusFailed)
	}
	if stored.ChapaStatus != "CANCELLED" {
		t.Fatalf("chapa_status = %q, want CANCELLED", stored.ChapaStatus)
	}
	for _, want := range []string{"CANCELLED", "100000", "1000"} {
		if !strings.Contains(stored.FailureReason, want) {
			t.Fatalf("failure_reason = %q, want it to mention %q", stored.FailureReason, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Payouts: a bulk batch is all-or-nothing
// ---------------------------------------------------------------------------

// One bad line must leave NOTHING behind. The bad line breaks a CHECK
// constraint, so the failure happens inside the database while the multi-row
// INSERT is half-way through - which is exactly the case where a naive
// line-by-line save would have left the first rows committed.
func TestPostgresPayouts_CreateAll_RollsBackCompletely(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)
	ctx := context.Background()

	batch := []*Payout{
		newPGPayout("po_good1", 1000),
		newPGPayout("po_good2", 2000),
		newPGPayout("po_bad", 0), // amount > 0 CHECK fails
	}

	if err := store.CreateAll(batch); err == nil {
		t.Fatal("a batch containing an invalid line was accepted")
	}

	if n := store.Count(); n != 0 {
		t.Fatalf("payouts stored = %d, want 0 after a failed batch", n)
	}
	for _, ref := range []string{"po_good1", "po_good2", "po_bad"} {
		if _, err := store.Get(ref); !errors.Is(err, errNotFound) {
			t.Fatalf("%s is still there after a failed batch (err = %v)", ref, err)
		}
	}

	// And the table really is empty, checked directly.
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM payouts`).Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 0 {
		t.Fatalf("payouts table has %d rows, want 0", rows)
	}

	// A good batch afterwards must still work: the failure left nothing behind
	// that blocks it.
	if err := store.CreateAll([]*Payout{newPGPayout("po_good1", 1000)}); err != nil {
		t.Fatalf("CreateAll after the failed batch: %v", err)
	}
	if n := store.Count(); n != 1 {
		t.Fatalf("payouts stored = %d, want 1", n)
	}
}

// A reference that is already stored rejects the WHOLE batch, not just that line.
func TestPostgresPayouts_CreateAll_ExistingReference_RejectsWholeBatch(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)

	if err := store.Create(newPGPayout("po_taken", 1000)); err != nil {
		t.Fatalf("Create: %v", err)
	}

	err := store.CreateAll([]*Payout{
		newPGPayout("po_new1", 1000),
		newPGPayout("po_taken", 1000),
	})
	if err == nil {
		t.Fatal("a batch reusing a stored reference was accepted")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v, want \"already exists\"", err)
	}

	if n := store.Count(); n != 1 {
		t.Fatalf("payouts stored = %d, want 1 (only the pre-existing row)", n)
	}
	if _, err := store.Get("po_new1"); !errors.Is(err, errNotFound) {
		t.Fatal("po_new1 was stored even though the batch was rejected")
	}
}

// The same reference twice inside ONE batch is refused before anything is sent.
func TestPostgresPayouts_CreateAll_ReferenceTwiceInBatch_IsRejected(t *testing.T) {
	pool := testPool(t)
	store := NewPostgresPayouts(pool)

	err := store.CreateAll([]*Payout{
		newPGPayout("po_twice", 1000),
		newPGPayout("po_twice", 2000),
	})
	if err == nil {
		t.Fatal("a batch with the same reference twice was accepted")
	}
	if !strings.Contains(err.Error(), "appears twice") {
		t.Fatalf("error = %v, want it to mention the reference appearing twice", err)
	}
	if n := store.Count(); n != 0 {
		t.Fatalf("payouts stored = %d, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// The schema itself: amounts and statuses
// ---------------------------------------------------------------------------

// "Over-limit" amounts are refused by the API (MAX_PAYOUT_CENTS, covered in
// payout_test.go) and nonsense amounts are refused by the database. This checks
// the second half of that promise directly against the tables, so a future
// migration that drops a CHECK cannot pass unnoticed.
func TestPostgresSchema_RejectsBadAmountsAndStatuses(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	cases := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "payment amount zero",
			sql:  insertPaymentSQL(),
			args: paymentValues(&Payment{Reference: "ref_bad1", Amount: 0, Currency: "ETB", Status: StatusPending, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}),
		},
		{
			name: "payment amount negative",
			sql:  insertPaymentSQL(),
			args: paymentValues(&Payment{Reference: "ref_bad2", Amount: -100, Currency: "ETB", Status: StatusPending, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}),
		},
		{
			name: "payment unknown status",
			sql:  insertPaymentSQL(),
			args: paymentValues(&Payment{Reference: "ref_bad3", Amount: 100, Currency: "ETB", Status: "refunded", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}),
		},
		{
			name: "payment reference too long",
			sql:  insertPaymentSQL(),
			args: paymentValues(&Payment{Reference: "ref_0123456789abcdefgh", Amount: 100, Currency: "ETB", Status: StatusPending, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}),
		},
		{
			name: "payout amount zero",
			sql:  insertPayoutSQL(1),
			args: payoutValues(&Payout{Reference: "po_bad1", Amount: 0, Currency: "ETB", Status: StatusPending, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}),
		},
		{
			name: "payout unknown status",
			sql:  insertPayoutSQL(1),
			args: payoutValues(&Payout{Reference: "po_bad2", Amount: 100, Currency: "ETB", Status: "reversed", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tc.sql, tc.args...)
			if err == nil {
				t.Fatalf("%s was accepted by the database", tc.name)
			}
			// 23514 is check_violation.
			if !strings.Contains(err.Error(), "23514") && !strings.Contains(err.Error(), "violates check constraint") {
				t.Fatalf("error = %v, want a CHECK violation", err)
			}
		})
	}

	// Nothing from the cases above may have been stored.
	var payments, payouts int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM payments), (SELECT count(*) FROM payouts)`).
		Scan(&payments, &payouts); err != nil {
		t.Fatalf("count: %v", err)
	}
	if payments != 0 || payouts != 0 {
		t.Fatalf("payments = %d, payouts = %d, want both 0", payments, payouts)
	}
}

// ---------------------------------------------------------------------------
// Migrations
// ---------------------------------------------------------------------------

// Running the migrations again must do nothing: that is what makes it safe to
// call on every startup.
func TestRunMigrations_IsIdempotent(t *testing.T) {
	pool := testPool(t) // testPool has already applied them once

	applied, err := RunMigrations(context.Background(), pool)
	if err != nil {
		t.Fatalf("second RunMigrations: %v", err)
	}
	if applied != 0 {
		t.Fatalf("applied = %d on a second run, want 0", applied)
	}
}

// The migration must be recorded exactly once, whatever ran it.
func TestRunMigrations_RecordsTheVersion(t *testing.T) {
	pool := testPool(t)

	var count int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM schema_migrations WHERE version = 1`).Scan(&count); err != nil {
		t.Fatalf("query schema_migrations: %v", err)
	}
	if count != 1 {
		t.Fatalf("schema_migrations has %d rows for version 1, want 1", count)
	}
}
