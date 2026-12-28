package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresPayouts is the real PayoutStore: the payouts table from
// migrations/0001_init.sql.
//
// For payouts the stakes are higher than for payments - a mistake here sends
// money out - so the properties the old JSON file only had inside one process
// are now enforced by the database:
//
//   - the reference is the PRIMARY KEY, and it is also what goes to Chapa as
//     merchant_reference and Idempotency-Key. One unique constraint therefore
//     stops a double payout, across restarts and across server instances;
//   - a batch is stored in ONE statement inside ONE transaction, so it lands
//     completely or not at all;
//   - "paid is final" is enforced by the locked SELECT + UPDATE in SetStatus.
type PostgresPayouts struct {
	pool *pgxpool.Pool
}

// NewPostgresPayouts wires a PayoutStore to an existing pool.
func NewPostgresPayouts(pool *pgxpool.Pool) *PostgresPayouts {
	return &PostgresPayouts{pool: pool}
}

// payoutColumns is the column list in the order payoutValues produces values,
// and payoutColumnCount must match both. Keeping the three together (and
// generating the $n placeholders from the count) is what stops a future edit
// from inserting, say, bank_slug into bank_name.
const payoutColumns = `reference, chapa_reference, amount, currency, status,
	account_name, account_number, bank_slug, bank_name, chapa_status, reason,
	failure_reason, created_at, updated_at`

const payoutColumnCount = 14

// payoutValues returns the column values of p, in payoutColumns order.
func payoutValues(p *Payout) []any {
	return []any{
		p.Reference, p.ChapaReference, p.Amount, p.Currency, p.Status,
		p.AccountName, p.AccountNumber, p.BankSlug, p.BankName, p.ChapaStatus, p.Reason,
		p.FailureReason, p.CreatedAt.UTC(), p.UpdatedAt.UTC(),
	}
}

// insertPayoutSQL builds the INSERT for `rows` payouts, with placeholders
// numbered from $1 upwards.
func insertPayoutSQL(rows int) string {
	var b strings.Builder
	b.WriteString("INSERT INTO payouts (")
	b.WriteString(payoutColumns)
	b.WriteString(") VALUES ")
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("(")
		for j := 1; j <= payoutColumnCount; j++ {
			if j > 1 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "$%d", i*payoutColumnCount+j)
		}
		b.WriteString(")")
	}
	return b.String()
}

// scanPayout reads one row. Timestamps are normalised to UTC for the same
// reason as in scanPayment: the JSON must not change just because the storage
// did.
func scanPayout(row pgx.Row) (Payout, error) {
	var p Payout
	err := row.Scan(
		&p.Reference, &p.ChapaReference, &p.Amount, &p.Currency, &p.Status,
		&p.AccountName, &p.AccountNumber, &p.BankSlug, &p.BankName, &p.ChapaStatus, &p.Reason,
		&p.FailureReason, &p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return Payout{}, err
	}
	p.CreatedAt = p.CreatedAt.UTC()
	p.UpdatedAt = p.UpdatedAt.UTC()
	return p, nil
}

// Create stores one payout. A reference that already exists is refused by the
// database (PRIMARY KEY) with the same message as before.
func (s *PostgresPayouts) Create(p *Payout) error {
	ctx := context.Background()

	if _, err := s.pool.Exec(ctx, insertPayoutSQL(1), payoutValues(p)...); err != nil {
		if isUniqueViolation(err) {
			return errPayoutExists(p.Reference)
		}
		return err
	}
	return nil
}

// CreateAll stores a whole batch atomically: every line, or none.
//
// The batch goes in as ONE multi-row INSERT inside ONE transaction. That single
// statement is why a failure halfway through cannot leave the first lines
// behind: either all rows are inserted or the statement does nothing at all.
//
// The two checks before it exist to give the caller the same precise errors the
// old store returned (those texts reach the client through the bulk endpoint):
// a reference twice inside the batch, and a reference already stored.
func (s *PostgresPayouts) CreateAll(payouts []*Payout) error {
	if len(payouts) == 0 {
		return nil
	}
	ctx := context.Background()

	references := make([]string, 0, len(payouts))
	seen := make(map[string]bool, len(payouts))
	for _, p := range payouts {
		if seen[p.Reference] {
			return errPayoutTwiceInBatch(p.Reference)
		}
		seen[p.Reference] = true
		references = append(references, p.Reference)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	taken, err := takenReferences(ctx, tx, references)
	if err != nil {
		return err
	}
	if len(taken) > 0 {
		return errPayoutExists(taken[0])
	}

	args := make([]any, 0, len(payouts)*payoutColumnCount)
	for _, p := range payouts {
		args = append(args, payoutValues(p)...)
	}
	if _, err := tx.Exec(ctx, insertPayoutSQL(len(payouts)), args...); err != nil {
		if isUniqueViolation(err) {
			// Only reachable if another process inserted the same reference
			// between our check and this INSERT. The transaction is aborted
			// now, so look the culprit up on a fresh connection to report the
			// same "already exists" error as usual.
			_ = tx.Rollback(ctx)
			if refs, qerr := takenReferences(ctx, s.pool, references); qerr == nil && len(refs) > 0 {
				return errPayoutExists(refs[0])
			}
		}
		return err
	}

	return tx.Commit(ctx)
}

// queryer is the part of pgxpool.Pool and pgx.Tx this file needs, so the
// "which of these references already exist" lookup can run inside the batch
// transaction or, after a failure, on its own.
type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// takenReferences returns the references from `references` that are already
// stored, in a stable order so a report about "which one" is reproducible.
func takenReferences(ctx context.Context, q queryer, references []string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT reference FROM payouts WHERE reference = ANY($1::text[]) ORDER BY reference`,
		references)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var taken []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		taken = append(taken, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return taken, nil
}

// Get returns a copy of the payout with this reference. A missing row wraps
// errNotFound; any other error is reported as-is so a caller can tell "does not
// exist" (404) from "could not look it up" (500).
func (s *PostgresPayouts) Get(reference string) (Payout, error) {
	ctx := context.Background()

	p, err := scanPayout(s.pool.QueryRow(ctx,
		`SELECT `+payoutColumns+` FROM payouts WHERE reference = $1`, reference))
	if errors.Is(err, pgx.ErrNoRows) {
		return Payout{}, errPayoutNotFound(reference)
	}
	if err != nil {
		return Payout{}, err
	}
	return p, nil
}

// SetChapaState records Chapa's reference and its raw status.
//
// Our own status is left alone on purpose: being accepted by Chapa is not the
// same as having been delivered, so the record stays "pending" until verify or
// a payout webhook says "paid".
func (s *PostgresPayouts) SetChapaState(reference, chapaReference, chapaStatus string) error {
	ctx := context.Background()

	tag, err := s.pool.Exec(ctx, `UPDATE payouts
		SET chapa_reference = $2, chapa_status = $3, updated_at = $4
		WHERE reference = $1`, reference, chapaReference, chapaStatus, time.Now().UTC())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errPayoutNotFound(reference)
	}
	return nil
}

// SetStatus moves a payout to status and reports whether anything changed.
//
// Same three steps as PostgresPayments.SetStatus, and here they are what stops a
// duplicated webhook from making the program believe a payout needs to be sent
// again:
//
//  1. SELECT ... FOR UPDATE locks the row for this transaction, so a second
//     caller waits and then re-reads the value the winner committed;
//  2. same status -> changed=false and no write; current status "paid" ->
//     changed=false and no write ("paid is final");
//  3. only a real transition writes, and it commits before the lock is released.
func (s *PostgresPayouts) SetStatus(reference, status string) (changed bool, err error) {
	ctx := context.Background()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var current string
	err = tx.QueryRow(ctx,
		`SELECT status FROM payouts WHERE reference = $1 FOR UPDATE`, reference).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errPayoutNotFound(reference)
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
		`UPDATE payouts SET status = $2, updated_at = $3 WHERE reference = $1`,
		reference, status, time.Now().UTC()); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// MarkPayoutPaid flips a payout to "paid" exactly once.
func (s *PostgresPayouts) MarkPayoutPaid(reference string) (changed bool, err error) {
	return s.SetStatus(reference, StatusPaid)
}

// MarkFailed closes a payout as failed and records WHY.
//
// It is only called when the failure is certain (Chapa refused the request with a
// 4xx, or verify found no payout at Chapa), so this is not a way to give up on a
// payout that might exist - those stay pending on purpose.
//
// The whole thing is ONE statement, and its WHERE clause carries two of the store
// rules: a row that is already failed is not touched (so the reason on a row is
// always the reason for the real transition), and "paid is final" cannot be walked
// back. Only the "does this reference exist at all" question needs a second look,
// and only when nothing was updated.
func (s *PostgresPayouts) MarkFailed(reference, failureReason string) (changed bool, err error) {
	ctx := context.Background()

	tag, err := s.pool.Exec(ctx, `
		UPDATE payouts
		SET status = $2, failure_reason = $3, updated_at = $4
		WHERE reference = $1
		  AND status <> $2     -- already failed: nothing to do
		  AND status <> $5     -- paid is final
		`,
		reference, StatusFailed, failureReason, time.Now().UTC(), StatusPaid)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() > 0 {
		return true, nil
	}

	// Nothing moved, which means one of three things: already failed, already
	// paid, or no such row. Only the last one is an error.
	if _, err := s.Get(reference); err != nil {
		return false, err
	}
	return false, nil
}

// MarkFailedAll closes the lines of a rejected BULK batch as failed in ONE
// statement, with the same reason on each.
//
// A batch is refused by Chapa as a unit, so its lines are closed as a unit: the
// operator does not have to chase several rows that failed for the same reason.
// References that are already paid or already failed are skipped exactly as
// MarkFailed would skip them, and the count that comes back is the number of rows
// that actually moved.
func (s *PostgresPayouts) MarkFailedAll(references []string, failureReason string) (changed int, err error) {
	if len(references) == 0 {
		return 0, nil
	}
	ctx := context.Background()

	tag, err := s.pool.Exec(ctx, `
		UPDATE payouts
		SET status = $2, failure_reason = $3, updated_at = $4
		WHERE reference = ANY($1::text[])
		  AND status <> $2     -- already failed: nothing to do
		  AND status <> $5     -- paid is final
		`,
		references, StatusFailed, failureReason, time.Now().UTC(), StatusPaid)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// Count reports how many payouts are stored. It exists for the tests (a
// rejected batch must leave the count unchanged); a database failure is logged
// and reported as -1 so a broken read can never look like "0 payouts".
func (s *PostgresPayouts) Count() int {
	ctx := context.Background()

	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM payouts`).Scan(&n); err != nil {
		log.Printf("could not count payouts: %s", ScrubSecrets(err.Error()))
		return -1
	}
	return n
}
