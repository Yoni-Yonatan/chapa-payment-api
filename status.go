package main

import "strings"

// Chapa v2 payment statuses, as returned in data.status by
// GET /v2/payments/{reference}/verify and in the "status" field of a webhook.
//
// Payouts report the same vocabulary (plus REVERSED), so this one mapping is
// shared by payments, direct charges and payouts.
//
// They are UPPERCASE in v2 (v1 used lowercase, and even "failed/cancelled"),
// which is why the comparison happens in exactly one place, here.
const (
	chapaStatusSuccess    = "SUCCESS"
	chapaStatusPending    = "PENDING"
	chapaStatusAuthNeeded = "AUTH_NEEDED"
	chapaStatusIncomplete = "INCOMPLETE"
	chapaStatusFailed     = "FAILED"
	chapaStatusCancelled  = "CANCELLED"
	chapaStatusBlocked    = "BLOCKED"

	// REVERSED is a payout-only outcome: the payout was sent and then the funds
	// came back. The money did NOT stay with the recipient, so it maps to
	// "failed" for the same reason FAILED does.
	chapaStatusReversed = "REVERSED"
)

// localStatusFromChapa maps a Chapa status onto the status WE store.
//
// The rules are deliberately asymmetric:
//
//   - Only SUCCESS means the money arrived. Nothing else is ever "paid".
//   - FAILED / CANCELLED / BLOCKED are terminal, so they become "failed".
//   - PENDING / AUTH_NEEDED / INCOMPLETE are still in flight - AUTH_NEEDED
//     just means the customer has not finished authorising yet - so they stay
//     "pending". Marking those failed would cancel an order that may well
//     complete a few seconds later.
//   - Anything we do not recognise stays "pending" on purpose. Guessing wrong
//     in the other direction either ships goods for free or cancels a live
//     order, so an unknown status is never allowed to do either.
func localStatusFromChapa(chapaStatus string) string {
	normalized := strings.ToUpper(strings.TrimSpace(chapaStatus))
	if normalized == chapaStatusSuccess {
		return StatusPaid
	}

	// Chapa also returns compound values such as "failed/cancelled", so check
	// each part on its own rather than only whole-string equality.
	for _, part := range strings.FieldsFunc(normalized, isStatusSeparator) {
		switch strings.TrimSpace(part) {
		case chapaStatusFailed, chapaStatusCancelled, chapaStatusBlocked, chapaStatusReversed:
			return StatusFailed
		}
	}

	return StatusPending
}

// isStatusSeparator reports whether r separates the parts of a compound status.
func isStatusSeparator(r rune) bool {
	return r == '/' || r == ',' || r == '|' || r == '+'
}
