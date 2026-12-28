package main

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// The in-memory stores below are TEST DOUBLES, not a second implementation we
// ship: this file ends in _test.go, so it is compiled only by "go test".
//
// They exist so the handler tests (routing, JSON, status codes, validation) run
// in milliseconds and without a database. The rules they keep are deliberately
// the same ones PostgresPayments / PostgresPayouts keep, so a handler test
// proves something real about the shapes the handlers rely on. The rules that
// must hold in the DATABASE itself are checked separately, against a real
// PostgreSQL, in pg_store_test.go.

// memPaymentStore is an in-memory PaymentStore.
type memPaymentStore struct {
	mu       sync.Mutex
	payments map[string]Payment
}

var _ PaymentStore = (*memPaymentStore)(nil)

func newMemPaymentStore() *memPaymentStore {
	return &memPaymentStore{payments: map[string]Payment{}}
}

func (s *memPaymentStore) Create(p *Payment) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.payments[p.Reference]; exists {
		return errPaymentExists(p.Reference)
	}
	s.payments[p.Reference] = *p
	return nil
}

func (s *memPaymentStore) Get(reference string) (Payment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return Payment{}, errPaymentNotFound(reference)
	}
	return p, nil // a copy: Payment has no pointer or map fields
}

func (s *memPaymentStore) SetCheckout(reference, checkoutURL, chapaReference string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return errPaymentNotFound(reference)
	}
	p.CheckoutURL = checkoutURL
	p.ChapaReference = chapaReference
	p.UpdatedAt = nowUTC()
	s.payments[reference] = p
	return nil
}

func (s *memPaymentStore) SetChargeCreated(reference, chapaReference, paymentMethod, authType, phone string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return errPaymentNotFound(reference)
	}
	p.ChapaReference = chapaReference
	p.PaymentMethod = paymentMethod
	p.AuthType = authType
	p.CustomerPhone = phone
	p.UpdatedAt = nowUTC()
	s.payments[reference] = p
	return nil
}

func (s *memPaymentStore) SetStatus(reference, status string) (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return false, errPaymentNotFound(reference)
	}
	if p.Status == status {
		return false, nil // already there
	}
	if p.Status == StatusPaid {
		return false, nil // paid is final
	}

	p.Status = status
	p.UpdatedAt = nowUTC()
	s.payments[reference] = p
	return true, nil
}

func (s *memPaymentStore) MarkPaid(reference string) (changed bool, err error) {
	return s.SetStatus(reference, StatusPaid)
}

// memPayoutStore is an in-memory PayoutStore.
type memPayoutStore struct {
	mu      sync.Mutex
	payouts map[string]Payout
}

var _ PayoutStore = (*memPayoutStore)(nil)

func newMemPayoutStore() *memPayoutStore {
	return &memPayoutStore{payouts: map[string]Payout{}}
}

func (s *memPayoutStore) Create(p *Payout) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.payouts[p.Reference]; exists {
		return errPayoutExists(p.Reference)
	}
	s.payouts[p.Reference] = *p
	return nil
}

// CreateAll checks the whole batch before storing any of it, which is the
// in-memory equivalent of the one-statement INSERT the Postgres store uses: no
// line is saved unless every line is acceptable.
func (s *memPayoutStore) CreateAll(payouts []*Payout) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	seen := make(map[string]bool, len(payouts))
	for _, p := range payouts {
		if seen[p.Reference] {
			return errPayoutTwiceInBatch(p.Reference)
		}
		seen[p.Reference] = true
	}
	for _, p := range payouts {
		if _, exists := s.payouts[p.Reference]; exists {
			return errPayoutExists(p.Reference)
		}
	}
	for _, p := range payouts {
		s.payouts[p.Reference] = *p
	}
	return nil
}

func (s *memPayoutStore) Get(reference string) (Payout, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payouts[reference]
	if !ok {
		return Payout{}, errPayoutNotFound(reference)
	}
	return p, nil
}

func (s *memPayoutStore) SetChapaState(reference, chapaReference, chapaStatus string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payouts[reference]
	if !ok {
		return errPayoutNotFound(reference)
	}
	p.ChapaReference = chapaReference
	p.ChapaStatus = chapaStatus
	p.UpdatedAt = nowUTC()
	s.payouts[reference] = p
	return nil
}

func (s *memPayoutStore) SetStatus(reference, status string) (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payouts[reference]
	if !ok {
		return false, errPayoutNotFound(reference)
	}
	if p.Status == status {
		return false, nil
	}
	if p.Status == StatusPaid {
		return false, nil
	}

	p.Status = status
	p.UpdatedAt = nowUTC()
	s.payouts[reference] = p
	return true, nil
}

func (s *memPayoutStore) MarkPayoutPaid(reference string) (changed bool, err error) {
	return s.SetStatus(reference, StatusPaid)
}

// MarkFailed keeps the same rules as PostgresPayouts.MarkFailed: a paid payout is
// left alone, and a payout that is already failed is not written again (so the
// reason on a row is the reason for the real transition).
func (s *memPayoutStore) MarkFailed(reference, failureReason string) (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payouts[reference]
	if !ok {
		return false, errPayoutNotFound(reference)
	}
	if p.Status == StatusFailed || p.Status == StatusPaid {
		return false, nil
	}

	p.Status = StatusFailed
	p.FailureReason = failureReason
	p.UpdatedAt = nowUTC()
	s.payouts[reference] = p
	return true, nil
}

// MarkFailedAll skips the references a single MarkFailed would skip and reports how
// many rows actually moved.
func (s *memPayoutStore) MarkFailedAll(references []string, failureReason string) (changed int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, reference := range references {
		p, ok := s.payouts[reference]
		if !ok || p.Status == StatusFailed || p.Status == StatusPaid {
			continue
		}
		p.Status = StatusFailed
		p.FailureReason = failureReason
		p.UpdatedAt = nowUTC()
		s.payouts[reference] = p
		changed++
	}
	return changed, nil
}

func (s *memPayoutStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.payouts)
}

// nowUTC is the clock the fake stores stamp updated_at with. It matches what the
// Postgres stores write, so a test comparing timestamps behaves the same against
// either implementation.
func nowUTC() time.Time {
	return time.Now().UTC()
}

// newTestPaymentStore and newTestPayoutStore are what the store-level tests call.
// They return the INTERFACE, so the same test bodies would work against any
// implementation; today they hand back the in-memory fakes.
func newTestPaymentStore(t *testing.T) PaymentStore {
	t.Helper()
	return newMemPaymentStore()
}

func newTestPayoutStore(t *testing.T) PayoutStore {
	t.Helper()
	return newMemPayoutStore()
}

// paymentStored and payoutStored are the "is this record there?" helpers the
// handler tests use. They keep the tests readable now that Get returns an error:
//   - not stored   -> (zero value, false), which is what the assertions check;
//   - a real error -> the test fails immediately, because a lookup that did not
//     work must never be mistaken for "not found".
func paymentStored(t *testing.T, store PaymentStore, reference string) (Payment, bool) {
	t.Helper()
	p, err := store.Get(reference)
	if errors.Is(err, errNotFound) {
		return Payment{}, false
	}
	if err != nil {
		t.Fatalf("Get(%s): %v", reference, err)
	}
	return p, true
}

func payoutStored(t *testing.T, store PayoutStore, reference string) (Payout, bool) {
	t.Helper()
	p, err := store.Get(reference)
	if errors.Is(err, errNotFound) {
		return Payout{}, false
	}
	if err != nil {
		t.Fatalf("Get(%s): %v", reference, err)
	}
	return p, true
}
