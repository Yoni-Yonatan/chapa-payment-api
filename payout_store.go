package main

import "time"

// Payout is one payout attempt: money going OUT of our Chapa balance to a bank
// account or mobile wallet. It is stored as a row in the payouts table (see
// migrations/0001_init.sql).
//
// It is a separate record type from Payment (money coming IN) and deliberately
// so: a payout's amount must match Chapa's EXACTLY (the fee is charged
// separately), while a payment may include a service fee. A problem with one
// kind of record therefore cannot corrupt the other.
type Payout struct {
	// Reference is OUR unique reference. It goes to Chapa as
	// "merchant_reference" (max 20 characters), it is the Idempotency-Key of the
	// create call, and it is what we verify later.
	//
	// It is also the PRIMARY KEY of the table, so the database - not just this
	// program - is what makes sending the same payout twice impossible.
	Reference string `json:"reference"`

	// ChapaReference is Chapa's own payout id.
	ChapaReference string `json:"chapa_reference,omitempty"`

	Amount   int64  `json:"amount"`   // integer cents (20100 = 201.00 ETB)
	Currency string `json:"currency"` // ETB
	Status   string `json:"status"`   // "pending" | "paid" | "failed"

	AccountName   string `json:"account_name"`
	AccountNumber string `json:"account_number"`
	BankSlug      string `json:"bank_slug"`
	BankName      string `json:"bank_name,omitempty"`

	// ChapaStatus is the raw UPPERCASE status Chapa last reported
	// (SUCCESS, PENDING, REVERSED...). It is kept for support and
	// reconciliation; our own Status is what the rest of the code acts on.
	ChapaStatus string `json:"chapa_status,omitempty"`

	Reason string `json:"reason,omitempty"`

	// FailureReason explains a "failed" payout in Chapa's own words, for example
	// "chapa error (HTTP 400): API transfers are disabled for this business". It
	// is only ever filled in when the failure is CERTAIN - see MarkFailed - and
	// it is empty on a payout that is pending or paid.
	//
	// It is deliberately a separate field from Reason: Reason is what WE were
	// asked to send (it goes to Chapa as the payout's reason), while
	// FailureReason is Chapa's answer about what happened.
	FailureReason string `json:"failure_reason,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PayoutStore is how the rest of the program stores payouts. The only real
// implementation is PostgresPayouts (pg_payouts.go); tests use an in-memory fake
// with the same rules (memstore_test.go).
//
// The rules match PaymentStore, and for payouts they matter even more because
// the consequence is money leaving the account:
//
//  1. references are unique. Because the reference is also the Idempotency-Key
//     sent to Chapa, this single rule is what stops a payout being sent twice,
//     and it now survives restarts and is shared by every server instance;
//  2. "paid" is FINAL — once a payout has been delivered we never move it away
//     from paid, so a late, duplicated or out-of-order event cannot make us
//     re-send money that already left;
//  3. everything else is idempotent — setting the status it already has changes
//     nothing and reports changed=false, which is what makes a webhook safe to
//     deliver twice;
//  4. exactly one caller reports changed=true for a given transition;
//  5. a bulk batch is all-or-nothing: either every line is stored or none is;
//  6. a failure is only recorded when it is CERTAIN, and the row then carries
//     Chapa's own explanation. A payout that might exist (Chapa never answered,
//     or answered 5xx) stays "pending" instead, because writing "failed" over a
//     payout that actually left the account would hide money that moved.
type PayoutStore interface {
	// Create stores a new payout and fails if the reference already exists.
	Create(p *Payout) error

	// CreateAll stores a whole batch of payouts atomically. If any reference is
	// already used, or appears twice inside the batch, NOTHING is stored.
	CreateAll(payouts []*Payout) error

	// Get returns a copy of the payout with this reference. A reference that is
	// not stored returns an error wrapping errNotFound; any other error means
	// the lookup itself failed.
	Get(reference string) (Payout, error)

	// SetChapaState records Chapa's own reference and its raw status. It is
	// called twice on purpose: right after creation (where our record
	// deliberately stays "pending", because being accepted is not being
	// delivered) and again from verify. A chapa_reference we failed to store at
	// creation is therefore still recovered later.
	SetChapaState(reference, chapaReference, chapaStatus string) error

	// SetStatus moves a payout to status and reports whether anything changed.
	// See rules 2-4 above.
	SetStatus(reference, status string) (changed bool, err error)

	// MarkPayoutPaid flips a payout to "paid" exactly once.
	MarkPayoutPaid(reference string) (changed bool, err error)

	// MarkFailed flips a payout to "failed" and records why.
	//
	// It must only be called when the failure is CERTAIN (Chapa refused with a
	// 4xx, or verify found no such payout at Chapa): a payout that might exist
	// must be left pending. Rules 2 and 3 still apply, so a paid payout is never
	// moved away from paid and a payout that is already failed changes nothing -
	// the reason that lands on the row is always the reason for a real transition.
	MarkFailed(reference, failureReason string) (changed bool, err error)

	// MarkFailedAll does MarkFailed for the lines of a rejected BULK batch in one
	// step, with the same reason on each, and reports how many rows actually
	// moved. Chapa refuses a batch as a unit, so its lines are closed as a unit.
	MarkFailedAll(references []string, failureReason string) (changed int, err error)

	// Count reports how many payouts are stored, so a caller (and the tests) can
	// assert that a rejected batch saved nothing.
	Count() int
}
