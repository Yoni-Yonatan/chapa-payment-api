package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
)

// Chapa v2 signs webhooks like this (from docs.chapa.global):
//
//	HMAC_SHA256(key = webhook_secret, message = raw HTTP request body)
//
// and sends the result as a lowercase hexadecimal string in the
// "x-chapa-signature" header.

// signPayload returns the lowercase hex HMAC-SHA256 of body keyed with secret.
// We also use it in tests to build a valid signature.
func signPayload(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// validSignature reports whether received (the hex string from the
// "x-chapa-signature" header) matches the HMAC-SHA256 of body.
//
// We decode both sides to bytes and compare with hmac.Equal. That is a
// constant-time comparison: it always takes the same amount of work, so an
// attacker cannot learn the correct signature one byte at a time by timing us.
//
// An EMPTY secret rejects everything. HMAC with an empty key is something anyone
// can compute, so accepting it would let anyone forge a webhook; the server also
// refuses to start without a secret (see Config.validate), and this is the second
// line of defence for the case where that check is bypassed.
func validSignature(secret string, body []byte, received string) bool {
	if secret == "" {
		return false
	}
	if received == "" {
		return false
	}

	got, err := hex.DecodeString(received)
	if err != nil {
		return false // not valid hex
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := mac.Sum(nil)

	return hmac.Equal(got, want)
}
