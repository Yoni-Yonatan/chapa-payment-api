package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresPayments is the real PaymentStore: the payments table from
// migrations/0001_init.sql.
//
// Every rule the old JSON store kept in memory is now kept by the database or
// by the SQL below:
//
//   - the reference is the PRIMARY KEY, so a duplicate is a 23505 unique
//     violation even if two servers race (the Go check alone was only correct
//     inside one process);
//   - "paid is final" is the WHERE clause of the UPDATE, inside a transaction
//     that locks the row first, so two webhooks for one payment cannot both
//     report changed=true;
//   - amount > 0 and status IN (...) are CHECK constraints.
type PostgresPayments struct {
	pool *pgxpool.Pool
}

// NewPostgresPayments wires a PaymentStore to an existing pool.
func NewPostgresPayments(pool *pgxpool.Pool) *PostgresPayments {
	return &PostgresPayments{pool: pool}
}

// paymentColumns is the column list in the exact order scanPayment expects. It
// is one constant so a SELECT and its Scan can never drift apart.
const paymentColumns = `reference, chapa_reference, amount, currency, status,
	checkout_url, customer_email, payment_method, customer_phone, auth_type,
	created_at, updated_at`

// paymentColumnCount must match the number of columns in paymentColumns and in
// paymentValues. The INSERT placeholders are generated from it, so a future edit
// that adds a column cannot silently put values in the wrong order.
const paymentColumnCount = 12

// paymentValues returns the column values of p, in paymentColumns order.
func paymentValues(p *Payment) []any {
	return []any{
		p.Reference, p.ChapaReference, p.Amount, p.Currency, p.Status,
		p.CheckoutURL, p.CustomerEmail, p.PaymentMethod, p.CustomerPhone, p.AuthType,
		p.CreatedAt.UTC(), p.UpdatedAt.UTC(),
	}
}

// insertPaymentSQL builds the single-row INSERT, placeholders from $1 upwards.
func insertPaymentSQL() string {
	var b strings.Builder
	b.WriteString("INSERT INTO payments (")
	b.WriteString(paymentColumns)
	b.WriteString(") VALUES (")
	for i := 1; i <= paymentColumnCount; i++ {
		if i > 1 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "$%d", i)
	}
	b.WriteString(")")
	return b.String()
}

// scanPayment reads one row. Timestamps are normalised to UTC so the JSON we
// return is identical to what the old file-based store produced (...T13:49:00Z),
// whatever time zone the database session happens to use.
func scanPayment(row pgx.Row) (Payment, error) {
	var p Payment
	err := row.Scan(
		&p.Reference, &p.ChapaReference, &p.Amount, &p.Currency, &p.Status,
		&p.CheckoutURL, &p.CustomerEmail, &p.PaymentMethod, &p.CustomerPhone, &p.AuthType,
		&p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return Payment{}, err
	}
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	return p, nil
}

// Create stores a new payment. A reference that already exists is refused by
// the database (PRIMARY KEY), and reported with the same message as before.
func (s *PostgresPayments) Create(p *Payment) error {
	ctx := context.Background()

	_, err := s.pool.Exec(ctx, insertPaymentSQL(), paymentValues(p)...)
	if err != nil {
		if isUniqueViolation(err) {
			return errPaymentExists(p.Reference)
		}
		return err
	}
	return nil
}

// Get returns a copy of the payment with this reference. A missing row is
// reported as an error wrapping errNotFound; any other error (the database is
// unreachable, the query failed) is returned as-is, so a caller can tell "this
// payment does not exist" (404) from "we could not look" (500).
func (s *PostgresPayments) Get(reference string) (Payment, error) {
	ctx := context.Background()

	p, err := scanPayment(s.pool.QueryRow(ctx,
		`SELECT `+paymentColumns+` FROM payments WHERE reference = $1`, reference))
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, errPaymentNotFound(reference)
	}
	if err != nil {
		return Payment{}, err
	}
	return p, nil
}

// SetCheckout saves the checkout URL and Chapa reference after a successful
// initialize call.
func (s *PostgresPayments) SetCheckout(reference, checkoutURL, chapaReference string) error {
	ctx := context.Background()

	tag, err := s.pool.Exec(ctx, `UPDATE payments
		SET checkout_url = $2, chapa_reference = $3, updated_at = $4
		WHERE reference = $1`, reference, checkoutURL, chapaReference, time.Now().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errPaymentNotFound(reference)
	}
	return nil
}

// SetChargeCreated records what Chapa returned when a direct charge was started.
// The status is deliberately NOT touched: the record stays "pending" until
// verify or a payment.* webhook says otherwise.
func (s *PostgresPayments) SetChargeCreated(reference, chapaReference, paymentMethod, authType, phone string) error {
	ctx := context.Background()

	tag, err := s.pool.Exec(ctx, `UPDATE payments
		SET chapa_reference = $2, payment_method = $3, auth_type = $4,
		    customer_phone = $5, updated_at = $6
		WHERE reference = $1`,
		reference, chapaReference, paymentMethod, authType, phone, time.Now().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errPaymentNotFound(reference)
	}
	return nil
}

// SetStatus moves a payment to status and reports whether anything changed.
//
// This is the heart of the concurrency guarantee, so it is worth reading the
// three steps:
//
//  1. SELECT ... FOR UPDATE takes the ROW LOCK and keeps it for this
//     transaction. A second webhook for the same reference blocks here instead
//     of reading a stale value. In READ COMMITTED (the default) the blocked
//     SELECT re-reads the row AFTER the lock is released, so it sees the value
//     the winner committed - not the one it would have seen a moment earlier.
//  2. The two rules are then decided in Go, exactly as the old in-memory store
//     decided them under its mutex: same status -> changed=false and NO write;
//     current status "paid" -> changed=false and NO write ("paid is final").
//  3. Only a real transition updates the row. The outcome is committed as one
//     unit, so the lock is released with the state already visible.
//
// The result: of N callers racing on one payment, exactly one sees true.
func (s *PostgresPayments) SetStatus(reference, status string) (changed bool, err error) {
	ctx := context.Background()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	// Roll back unless the commit below happened; a rollback after a successful
	// commit is a harmless no-op. This also releases the row lock on every early
	// return, which is what keeps "changed=false, no write" paths cheap.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var current string
	err = tx.QueryRow(ctx,
		`SELECT status FROM payments WHERE reference = $1 FOR UPDATE`, reference).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errPaymentNotFound(reference)
	}
	if err != nil {
		return false, err
	}

	if current == status {
		return false, nil // already there: nothing to write
	}
	if current == StatusPaid {
		return false, nil // already paid: never downgrade
	}

	if _, err := tx.Exec(ctx,
		`UPDATE payments SET status = $2, updated_at = $3 WHERE reference = $1`,
		reference, status, time.Now().UTC()); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// MarkPaid flips a payment to "paid" exactly once, so a duplicate webhook
// cannot report a change twice.
func (s *PostgresPayments) MarkPaid(reference string) (changed bool, err error) {
	return s.SetStatus(reference, StatusPaid)
}
