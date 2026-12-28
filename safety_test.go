package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// These tests cover the safety review findings that were fixed:
//   P1 - LOCAL_API_TOKEN (a bearer token on every API route) and the bind host
//   P2 - the CHAPA_WEBHOOK_SECRET startup + verify guards
// The Chapa API itself is never contacted: the shared fake from the other test
// files stands in for it.

// ---------------------------------------------------------------------------
// P1: configuration
// ---------------------------------------------------------------------------

// TestConfig_Validate_RefusesToStartWhenRequiredValuesAreMissing covers the
// fail-fast rules: a server without our own token, without a webhook secret,
// without a database, or with a non-positive payout cap must not start.
func TestConfig_Validate_RefusesToStartWhenRequiredValuesAreMissing(t *testing.T) {
	complete := Config{
		Host:               defaultHost,
		Port:               "3000",
		ChapaSecretKey:     "CHAPA_TEST_placeholder",
		ChapaWebhookSecret: "a-long-random-string",
		LocalAPIToken:      "a-long-local-token",
		MaxPayoutCents:     defaultMaxPayoutCents,
		// A placeholder, not a real connection string: validate() must never
		// connect, it only checks that something was configured.
		DatabaseURL: "postgres://someone:secret@127.0.0.1:5432/example?sslmode=disable",
	}
	if err := complete.validate(); err != nil {
		t.Fatalf("a complete config should validate, got: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*Config)
	}{
		{"empty LOCAL_API_TOKEN", func(c *Config) { c.LocalAPIToken = "" }},
		{"empty CHAPA_WEBHOOK_SECRET", func(c *Config) { c.ChapaWebhookSecret = "" }},
		{"empty DATABASE_URL", func(c *Config) { c.DatabaseURL = "" }},
		{"non-postgres DATABASE_URL", func(c *Config) { c.DatabaseURL = "mysql://someone:secret@127.0.0.1:3306/example" }},
		{"zero MAX_PAYOUT_CENTS", func(c *Config) { c.MaxPayoutCents = 0 }},
		{"negative MAX_PAYOUT_CENTS", func(c *Config) { c.MaxPayoutCents = -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := complete
			tc.mut(&c)
			if err := c.validate(); err == nil {
				t.Fatalf("config with %s should be refused, but validate() passed", tc.name)
			}
		})
	}
}

// TestLoadConfig_DefaultsHostToLoopback checks the safe default: the server binds
// 127.0.0.1, not every interface.
func TestLoadConfig_DefaultsHostToLoopback(t *testing.T) {
	// Set to empty so the developer's own .env cannot leak into the test: an
	// existing (empty) environment value is preferred over the file.
	t.Setenv("HOST", "")
	t.Setenv("PORT", "")
	t.Setenv("MAX_PAYOUT_CENTS", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Host != defaultHost {
		t.Errorf("Host = %q, want %q", cfg.Host, defaultHost)
	}
	if cfg.Port != "3000" {
		t.Errorf("Port = %q, want 3000", cfg.Port)
	}
	if cfg.MaxPayoutCents != defaultMaxPayoutCents {
		t.Errorf("MaxPayoutCents = %d, want %d", cfg.MaxPayoutCents, defaultMaxPayoutCents)
	}
}

// TestLoadConfig_HostOverride proves the host is configurable.
func TestLoadConfig_HostOverride(t *testing.T) {
	t.Setenv("HOST", "0.0.0.0")
	t.Setenv("MAX_PAYOUT_CENTS", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.Host != "0.0.0.0" {
		t.Errorf("Host = %q, want 0.0.0.0", cfg.Host)
	}
}

// TestLoadConfig_RejectsBadPayoutCap: a typo in MAX_PAYOUT_CENTS must be an
// error, never a silently weaker (or absent) cap.
func TestLoadConfig_RejectsBadPayoutCap(t *testing.T) {
	for _, raw := range []string{"abc", "0", "-5", "1.5", "100abc"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("MAX_PAYOUT_CENTS", raw)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("MAX_PAYOUT_CENTS=%q should be rejected", raw)
			}
		})
	}
}

// TestBulkPayoutsEnabled_DefaultsOffAndRejectsTypos: the switch that can re-enable
// 100x batches must be OFF unless somebody plainly turns it on, and a value it does
// not understand must stop the server rather than be read as "off" (which would let
// an operator believe bulk is on) or as "on" (which would let a typo arm it).
func TestBulkPayoutsEnabled_DefaultsOffAndRejectsTypos(t *testing.T) {
	t.Run("unset means off", func(t *testing.T) {
		t.Setenv("BULK_PAYOUTS_ENABLED", "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.BulkPayoutsEnabled {
			t.Fatal("bulk payouts are enabled by default; they must be off")
		}
	})

	t.Run("a zero Config refuses bulk", func(t *testing.T) {
		var cfg Config
		if cfg.BulkPayoutsEnabled {
			t.Fatal("the zero Config must not enable bulk payouts")
		}
	})

	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"1", true}, {"true", true}, {"TRUE", true}, {"yes", true}, {"on", true}, {" On ", true},
		{"0", false}, {"false", false}, {"no", false}, {"off", false},
	} {
		t.Run("value "+tc.raw, func(t *testing.T) {
			t.Setenv("BULK_PAYOUTS_ENABLED", tc.raw)
			cfg, err := loadConfig()
			if err != nil {
				t.Fatalf("loadConfig(%q): %v", tc.raw, err)
			}
			if cfg.BulkPayoutsEnabled != tc.want {
				t.Fatalf("BULK_PAYOUTS_ENABLED=%q gave %v, want %v", tc.raw, cfg.BulkPayoutsEnabled, tc.want)
			}
		})
	}

	for _, raw := range []string{"ture", "enable", "2", "y", "-1"} {
		t.Run("typo "+raw, func(t *testing.T) {
			t.Setenv("BULK_PAYOUTS_ENABLED", raw)
			if _, err := loadConfig(); err == nil {
				t.Fatalf("BULK_PAYOUTS_ENABLED=%q should be rejected", raw)
			}
		})
	}
}

// TestTokenMatches exercises the constant-time bearer comparison directly.
func TestTokenMatches(t *testing.T) {
	cases := []struct {
		name   string
		token  string
		header string
		want   bool
	}{
		{"exact", "s3cret", "Bearer s3cret", true},
		{"surrounding spaces", "s3cret", "Bearer  s3cret ", true},
		{"too long", "s3cret", "Bearer s3cretx", false},
		{"wrong value", "s3cret", "Bearer wrong", false},
		{"missing scheme", "s3cret", "s3cret", false},
		{"empty after scheme", "s3cret", "Bearer ", false},
		{"empty header", "s3cret", "", false},
		{"no configured token refuses everyone", "", "Bearer anything", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := tokenMatches(c.token, c.header); got != c.want {
				t.Fatalf("tokenMatches(%q, %q) = %v, want %v", c.token, c.header, got, c.want)
			}
		})
	}
}

// TestRoutes_RequireBearerToken goes through the real router: the API routes are
// closed without a valid token and open with one.
func TestRoutes_RequireBearerToken(t *testing.T) {
	fake := newPayoutFake("SUCCESS", 1000)
	app, _ := newPayoutApp(t, fake)
	app.cfg.LocalAPIToken = "test-local-token"

	mux := http.NewServeMux()
	app.registerRoutes(mux)

	getBalance := func(header string) int {
		req := httptest.NewRequest(http.MethodGet, "/balance", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"wrong token", "Bearer nope", http.StatusUnauthorized},
		{"wrong scheme", "Basic test-local-token", http.StatusUnauthorized},
		{"correct token", "Bearer test-local-token", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := getBalance(c.header); got != c.want {
				t.Fatalf("GET /balance (Authorization %q) = %d, want %d", c.header, got, c.want)
			}
		})
	}

	// A money-moving route is guarded the same way.
	req := httptest.NewRequest(http.MethodPost, "/payouts", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /payouts with no token = %d, want 401", rec.Code)
	}
}

// TestRoutes_WebhookUsesSignatureNotToken proves the webhook route is the one
// exception: it is NOT guarded by the API token, it is guarded by its signature.
func TestRoutes_WebhookUsesSignatureNotToken(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	app.cfg.LocalAPIToken = "test-local-token"
	seed(t, store, "ref_hook", 10000, "ETB")

	mux := http.NewServeMux()
	app.registerRoutes(mux)

	body := paymentWebhookBody("ref_hook")

	// (a) Correctly signed, with NO Authorization header: accepted.
	req := httptest.NewRequest(http.MethodPost, "/webhooks/chapa", bytes.NewReader(body))
	req.Header.Set("x-chapa-signature", signPayload("test-secret", body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("signed webhook without API token = %d, want 200 (body: %s)", rec.Code, rec.Body)
	}
	if p, _ := store.Get("ref_hook"); p.Status != StatusPaid {
		t.Fatalf("payment status = %q, want %q", p.Status, StatusPaid)
	}

	// (b) Unsigned, with no token either: still rejected by the signature gate.
	req2 := httptest.NewRequest(http.MethodPost, "/webhooks/chapa", bytes.NewReader(body))
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook = %d, want 401", rec2.Code)
	}
}

// ---------------------------------------------------------------------------
// P2: webhook secret
// ---------------------------------------------------------------------------

// TestValidSignature_EmptySecretRejectsEverything: HMAC with an empty key is
// something anyone can compute, so an empty secret must accept NOTHING - even a
// signature computed with that same empty key.
func TestValidSignature_EmptySecretRejectsEverything(t *testing.T) {
	body := []byte(`{"hello":"world"}`)

	forged := signPayload("", body)
	if validSignature("", body, forged) {
		t.Fatal("validSignature accepted a signature computed with an empty secret")
	}
	if validSignature("", body, "") {
		t.Fatal("validSignature accepted a missing signature")
	}

	// The normal path must still work, so the guard did not break real webhooks.
	good := signPayload("real-secret", body)
	if !validSignature("real-secret", body, good) {
		t.Fatal("validSignature rejected a correct signature for a real secret")
	}
	if validSignature("real-secret", body, forged) {
		t.Fatal("validSignature accepted a signature made with the wrong secret")
	}
}

// TestWebhook_EmptySecretRejectsEveryRequest is the same guard seen through the
// handler, for the case where the startup check was bypassed.
func TestWebhook_EmptySecretRejectsEveryRequest(t *testing.T) {
	app, store := newTestApp(t, fakeVerify(10000, "ETB"))
	app.cfg.ChapaWebhookSecret = "" // simulate a server that started without a secret
	seed(t, store, "ref_nosecret", 10000, "ETB")

	body := paymentWebhookBody("ref_nosecret")
	req := httptest.NewRequest(http.MethodPost, "/webhooks/chapa", bytes.NewReader(body))
	req.Header.Set("x-chapa-signature", signPayload("", body))
	rec := httptest.NewRecorder()
	app.handleChapaWebhook(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("webhook with an empty secret = %d, want 401 (body: %s)", rec.Code, rec.Body)
	}
	if p, _ := store.Get("ref_nosecret"); p.Status != StatusPending {
		t.Fatalf("payment status = %q, want it untouched at %q", p.Status, StatusPending)
	}
}
