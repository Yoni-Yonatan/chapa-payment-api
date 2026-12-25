package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Payment is one payment attempt. We keep it in memory and mirror it to a
// JSON file so the data survives a server restart.
type Payment struct {
	// Reference is OUR unique reference. We send it to Chapa as
	// "merchant_reference" (max 20 characters) and use it as the URL path
	// when we verify the payment later.
	Reference string `json:"reference"`

	// ChapaReference is Chapa's own id (the last part of checkout_url).
	ChapaReference string `json:"chapa_reference,omitempty"`

	Amount        int64     `json:"amount"`   // integer cents (10000 = 100.00 ETB)
	Currency      string    `json:"currency"` // ETB, USD, UGX or DJF
	Status        string    `json:"status"`   // "pending" | "paid" | "failed"
	CheckoutURL   string    `json:"checkout_url,omitempty"`
	CustomerEmail string    `json:"customer_email,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Payment status values.
const (
	StatusPending = "pending"
	StatusPaid    = "paid"
	StatusFailed  = "failed"
)

// Store keeps payments in memory and writes them to a JSON file.
//
// A sync.Mutex guards the map AND the file, so it is safe to use from many
// HTTP requests at the same time (for example two webhooks arriving together).
type Store struct {
	mu       sync.Mutex
	path     string
	payments map[string]*Payment
}

// NewStore creates a store and loads any existing payments from path.
func NewStore(path string) (*Store, error) {
	s := &Store{path: path, payments: map[string]*Payment{}}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// load reads the JSON file into memory. A missing or empty file is OK.
func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // first run: the file does not exist yet
		}
		return err
	}
	if len(data) == 0 {
		return nil
	}

	var list []*Payment
	if err := json.Unmarshal(data, &list); err != nil {
		return fmt.Errorf("read %s: %w", s.path, err)
	}
	for _, p := range list {
		s.payments[p.Reference] = p
	}
	return nil
}

// saveLocked writes every payment to disk safely:
//  1. write a temporary file in the same folder
//  2. fsync it
//  3. rename it over the real file
//
// Rename is atomic on one filesystem, so a reader never sees half-written
// JSON. The caller must already hold s.mu.
func (s *Store) saveLocked() error {
	list := make([]*Payment, 0, len(s.payments))
	for _, p := range s.payments {
		list = append(list, p)
	}

	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(s.path), "payments-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	// If we return early (error), remove the leftover temp file.
	defer func() {
		if _, statErr := os.Stat(tmpName); statErr == nil {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmpName, s.path)
}

// Create stores a new payment. It fails if the reference already exists.
func (s *Store) Create(p *Payment) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.payments[p.Reference]; exists {
		return fmt.Errorf("payment %s already exists", p.Reference)
	}
	s.payments[p.Reference] = p
	return s.saveLocked()
}

// Get returns a copy of the payment with this reference.
// Returning a copy keeps callers from changing the stored value by accident.
func (s *Store) Get(reference string) (Payment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return Payment{}, false
	}
	return *p, true
}

// SetCheckout saves the checkout URL and Chapa reference after a successful
// initialize call.
func (s *Store) SetCheckout(reference, checkoutURL, chapaReference string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return fmt.Errorf("payment %s not found", reference)
	}
	p.CheckoutURL = checkoutURL
	p.ChapaReference = chapaReference
	p.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

// SetStatus moves a payment to status and reports whether anything changed.
//
// Two rules make this safe to call from several places (webhook, reconcile
// endpoint) at the same time:
//
//  1. "paid" is FINAL. Once money has arrived we never move a payment away
//     from it, so a late, duplicated or out-of-order event cannot un-pay it.
//  2. Everything else is idempotent: setting the status it already has
//     changes nothing and reports changed=false.
//
// The whole read-modify-write happens under s.mu, so two callers racing on the
// same payment cannot both report changed=true.
func (s *Store) SetStatus(reference, status string) (changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, ok := s.payments[reference]
	if !ok {
		return false, fmt.Errorf("payment %s not found", reference)
	}
	if p.Status == status {
		return false, nil // already there: nothing to write
	}
	if p.Status == StatusPaid {
		return false, nil // already paid: never downgrade
	}

	p.Status = status
	p.UpdatedAt = time.Now().UTC()
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// MarkPaid flips a payment to "paid" EXACTLY ONCE.
//
// It returns changed=false when the payment was already paid (a duplicate
// webhook), so the caller can tell the two cases apart. Because the whole
// read-modify-write happens under s.mu, two webhooks that arrive at the same
// moment cannot both flip it: the first changes it, the second sees "paid".
func (s *Store) MarkPaid(reference string) (changed bool, err error) {
	return s.SetStatus(reference, StatusPaid)
}
