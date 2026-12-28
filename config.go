package main

import (
	"bufio"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
)

// Config holds the settings the app needs at runtime.
// Values come from environment variables, or from a local ".env" file
// that we load ourselves.
type Config struct {
	// Host is the interface the HTTP server binds to. It defaults to 127.0.0.1
	// so the API is NOT reachable from the network unless you opt in with HOST.
	Host string // e.g. "127.0.0.1"

	Port string // e.g. "3000"

	ChapaSecretKey     string // server key used to talk to Chapa (test key)
	ChapaWebhookSecret string // secret we share with Chapa to sign webhooks

	// LocalAPIToken is OUR OWN bearer token, unrelated to Chapa's keys. Every
	// route except the Chapa webhook requires it, so this server is not open to
	// anyone who can reach the port.
	LocalAPIToken string

	// MaxPayoutCents is the hard ceiling for a single payout and for the total of
	// one bulk batch, in integer cents. It is a local safety rail on top of
	// Chapa's own per-bank limits.
	MaxPayoutCents int64

	// BulkPayoutsEnabled turns POST /payouts/bulk back on. It is OFF by default,
	// because Chapa's bulk endpoint has been measured creating a batch at 100x the
	// amount we sent (1000 cents went out as 1,000.00 ETB). Until Chapa says what
	// that endpoint really takes, bulk payouts are refused - see
	// bulkPayoutsDisabledMessage - and a single payout, which settles correctly,
	// is the way to send money.
	BulkPayoutsEnabled bool

	// DatabaseURL is the PostgreSQL connection string. It CONTAINS A PASSWORD, so
	// it must never be logged: use DatabaseTarget(c.DatabaseURL) for logs and
	// ScrubSecrets for driver errors.
	DatabaseURL string
}

// defaultHost keeps the server on the loopback interface. Binding all
// interfaces is an explicit choice (HOST=0.0.0.0), not the default.
const defaultHost = "127.0.0.1"

// defaultMaxPayoutCents is the safe test-mode ceiling: 100000 cents = 1000.00 ETB.
const defaultMaxPayoutCents int64 = 100000

// GetEnvDefault returns the environment value for key, or fallback if empty.
func GetEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// loadDotEnv parses a simple ".env" file: one KEY=VALUE per line.
// - Blank lines and lines starting with '#' are ignored.
// - Surrounding quotes are stripped: KEY="value" -> value.
// - A real environment variable that already exists wins (we never overwrite it).
// - A missing file is not an error (production may use real env vars).
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}

		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)

		if key == "" {
			continue
		}
		// Only set it if the environment does not already define it.
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
}

// loadConfig reads environment variables. Environment values take precedence;
// falling back to defaults. A local ".env" file is optional (not required).
//
// It returns an error only when a value is present but unusable (an unparsable
// MAX_PAYOUT_CENTS). Missing REQUIRED values are reported by Config.validate.
func loadConfig() (Config, error) {
	loadDotEnv(".env")

	maxCents, err := maxPayoutCentsFromEnv(os.Getenv("MAX_PAYOUT_CENTS"))
	if err != nil {
		return Config{}, err
	}

	bulkEnabled, err := boolFromEnv("BULK_PAYOUTS_ENABLED", os.Getenv("BULK_PAYOUTS_ENABLED"))
	if err != nil {
		return Config{}, err
	}

	return Config{
		Host:               GetEnvDefault("HOST", defaultHost),
		Port:               GetEnvDefault("PORT", "3000"),
		ChapaSecretKey:     os.Getenv("CHAPA_SECRET_KEY"),
		ChapaWebhookSecret: os.Getenv("CHAPA_WEBHOOK_SECRET"),
		LocalAPIToken:      os.Getenv("LOCAL_API_TOKEN"),
		MaxPayoutCents:     maxCents,
		BulkPayoutsEnabled: bulkEnabled,
		DatabaseURL:        strings.TrimSpace(os.Getenv("DATABASE_URL")),
	}, nil
}

// maxPayoutCentsFromEnv parses MAX_PAYOUT_CENTS. Empty means "use the default";
// anything that is not a positive whole number of cents is an error, because a
// typo here would silently weaken the payout cap.
func maxPayoutCentsFromEnv(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultMaxPayoutCents, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("MAX_PAYOUT_CENTS %q is not a whole number of cents: %w", raw, err)
	}
	if v <= 0 {
		return 0, fmt.Errorf("MAX_PAYOUT_CENTS must be greater than 0, got %d", v)
	}
	return v, nil
}

// boolFromEnv parses an on/off switch from the environment. An empty value means
// false, which is what makes every such switch default to OFF.
//
// A value we do not recognise is an ERROR, not "false". These switches guard money
// leaving the account, so a typo must neither turn a feature on by accident nor
// leave it off while somebody believes it is on: either way the server refuses to
// start and says which name is wrong.
func boolFromEnv(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return false, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s %q is not a yes/no value; use 1/true/yes/on or 0/false/no/off", name, raw)
	}
}

// validate reports why the server must NOT start, or nil when the config is
// usable. The required secrets are checked here so a misconfigured server fails
// loudly at startup instead of accepting requests it cannot secure.
func (c Config) validate() error {
	if c.LocalAPIToken == "" {
		return errors.New("LOCAL_API_TOKEN is empty; set it in .env so the API is not open to anyone")
	}
	if c.ChapaWebhookSecret == "" {
		return errors.New("CHAPA_WEBHOOK_SECRET is empty; without it webhook signatures would be forgeable")
	}
	if c.MaxPayoutCents <= 0 {
		return errors.New("MAX_PAYOUT_CENTS must be greater than 0")
	}
	// Payments and payouts live in PostgreSQL. Without a connection string there
	// is nowhere to store them, so refuse to start rather than serve requests
	// that could never be saved.
	if c.DatabaseURL == "" {
		return errors.New("DATABASE_URL is empty; set it in .env (payments and payouts are stored in PostgreSQL)")
	}
	if i := strings.Index(c.DatabaseURL, "://"); i > 0 {
		switch scheme := strings.ToLower(c.DatabaseURL[:i]); scheme {
		case "postgres", "postgresql":
		default:
			return fmt.Errorf("DATABASE_URL starts with %q; it must be a postgres:// connection string", scheme)
		}
	}
	return nil
}

// logConfigSummary prints safe, NON-SECRET information about the loaded
// configuration. It never prints the keys themselves, but it makes a missing
// or wrong-looking key obvious at startup (a common cause of Chapa 401s).
func (c Config) logConfigSummary() {
	log.Printf("config: listening on %s:%s", c.Host, c.Port)
	log.Printf("config: CHAPA_SECRET_KEY %s", describeSecretKey(c.ChapaSecretKey))
	log.Printf("config: LOCAL_API_TOKEN %s", describeLocalToken(c.LocalAPIToken))
	log.Printf("config: MAX_PAYOUT_CENTS=%d", c.MaxPayoutCents)
	if c.BulkPayoutsEnabled {
		log.Printf("config: POST /payouts/bulk is ENABLED (BULK_PAYOUTS_ENABLED is on)")
	} else {
		log.Printf("config: POST /payouts/bulk is DISABLED; use POST /payouts once per line")
	}
	// host:port/database only - never the user name, never the password.
	log.Printf("config: database %s", DatabaseTarget(c.DatabaseURL))
	if c.ChapaWebhookSecret == "" {
		log.Printf("config: WARNING CHAPA_WEBHOOK_SECRET is empty; every webhook will fail the signature check")
	}
	log.Printf("config: NOTE .env is read once at startup - restart the server after changing it")
}

// describeLocalToken says whether our own API token is set, WITHOUT ever printing
// it. Only the length is revealed, which is enough to confirm the right value was
// loaded.
func describeLocalToken(token string) string {
	if token == "" {
		return "is MISSING (set LOCAL_API_TOKEN in .env)"
	}
	return fmt.Sprintf("is set (%d characters)", len(token))
}

// describeSecretKey returns a masked description of a Chapa key (never the key).
func describeSecretKey(key string) string {
	switch {
	case key == "":
		return "is MISSING (set CHAPA_SECRET_KEY in .env)"
	case strings.HasPrefix(key, "CHAPA_TEST_"):
		return fmt.Sprintf("looks OK for v2 test mode (CHAPA_TEST_..., %d characters)", len(key))
	case strings.HasPrefix(key, "CHAPA_LIVE_"):
		return "is a v2 LIVE key, but this project runs in test mode. Use a CHAPA_TEST_... key"
	case strings.HasPrefix(key, "CHASECK"):
		return "is a Chapa v1 secret key (CHASECK...). API v2 needs a CHAPA_TEST_... key"
	case strings.HasPrefix(key, "CHAPUBK"):
		return "is a public key (CHAPUBK...). You need the v2 private key (CHAPA_TEST_...)"
	default:
		return "has an unexpected format; API v2 keys start with CHAPA_TEST_ (or CHAPA_LIVE_)"
	}
}
