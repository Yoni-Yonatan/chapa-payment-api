package main

import "time"

// Payment is one payment attempt: money coming IN. It is stored as a row in the
// payments table (see migrations/0001_init.sql) and mirrored to callers as JSON.
type Payment struct {
	// Reference is OUR unique reference. We send it to Chapa as
	// "merchant_reference" (max 20 characters) and use it as the URL path
	// when we verify the payment later. It is the PRIMARY KEY of the table,
	// so a duplicate is refused by the database itself.
	Reference string `json:"reference"`

	// ChapaReference is Chapa's own id (the last part of checkout_url).
	ChapaReference string `json:"chapa_reference,omitempty"`

	Amount        int64  `json:"amount"`   // integer cents (10000 = 100.00 ETB)
	Currency      string `json:"currency"` // ETB, USD, UGX or DJF
	Status        string `json:"status"`   // "pending" | "paid" | "failed"
	CheckoutURL   string `json:"checkout_url,omitempty"`
	CustomerEmail string `json:"customer_email,omitempty"`

	// Direct-charge fields. They stay empty for a hosted checkout payment.
	//
	// A direct charge is stored as an ordinary Payment on purpose, so it reuses
	// the same GET /payments/{reference} and POST /payments/{reference}/verify
	// endpoints. PaymentMethod is the wallet slug we charged ("telebirr"),
	// AuthType is what the customer had to do to authorize it ("USSD", or an OTP
	// type), and CustomerPhone is the wallet's number.
	PaymentMethod string `json:"payment_method,omitempty"`
	CustomerPhone string `json:"customer_phone,omitempty"`
	AuthType      string `json:"auth_type,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Payment status values.
const (
	StatusPending = "pending"
	StatusPaid    = "paid"
	StatusFailed  = "failed"
)

// PaymentStore is how the rest of the program stores payments. The only real
// implementation is PostgresPayments (pg_payments.go); tests use an in-memory
// fake with the same rules (memstore_test.go).
//
// The methods keep the exact behaviour the handlers already relied on when this
// was a JSON file, so no handler had to change beyond the type it holds:
//
//  1. references are unique — a duplicate is refused;
//  2. "paid" is FINAL — once money has arrived the record never leaves paid,
//     so a late, duplicated or out-of-order event cannot un-pay it;
//  3. everything else is idempotent — setting the status a record already has
//     changes nothing and reports changed=false;
//  4. exactly one caller reports changed=true — two webhooks arriving at the
//     same moment must not both count as a change;
//  5. reading returns a COPY, so a caller cannot change stored state by accident.
type PaymentStore interface {
	// Create stores a new payment and fails if the reference already exists.
	Create(p *Payment) error

	// Get returns a copy of the payment with this reference. A reference that is
	// not stored returns an error wrapping errNotFound; any other error means
	// the lookup itself failed. Callers must tell the two apart: a 404 for a
	// payment that does not exist, a 500 for "we could not look".
	Get(reference string) (Payment, error)

	// SetCheckout saves the checkout URL and Chapa reference after a successful
	// initialize call.
	SetCheckout(reference, checkoutURL, chapaReference string) error

	// SetChargeCreated records what Chapa returned when a direct charge was
	// started. The record deliberately stays "pending": Chapa accepting the
	// request is not the same as the customer having paid.
	SetChargeCreated(reference, chapaReference, paymentMethod, authType, phone string) error

	// SetStatus moves a payment to status and reports whether anything changed.
	// See rules 2-4 above.
	SetStatus(reference, status string) (changed bool, err error)

	// MarkPaid flips a payment to "paid" exactly once.
	MarkPaid(reference string) (changed bool, err error)
}
