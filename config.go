package main

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"strings"
)

// Config holds the settings the app needs at runtime.
// Values come from environment variables, or from a local ".env" file
// that we load ourselves (we are not allowed to use third-party packages).
type Config struct {
	Port               string // e.g. "3000"
	ChapaSecretKey     string // server key used to talk to Chapa (test key)
	ChapaWebhookSecret string // secret we share with Chapa to sign webhooks
}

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
func loadConfig() Config {
	loadDotEnv(".env")

	return Config{
		Port:               GetEnvDefault("PORT", "3000"),
		ChapaSecretKey:     os.Getenv("CHAPA_SECRET_KEY"),
		ChapaWebhookSecret: os.Getenv("CHAPA_WEBHOOK_SECRET"),
	}
}

// logConfigSummary prints safe, NON-SECRET information about the loaded
// configuration. It never prints the keys themselves, but it makes a missing
// or wrong-looking key obvious at startup (a common cause of Chapa 401s).
func (c Config) logConfigSummary() {
	log.Printf("config: PORT=%s", c.Port)
	log.Printf("config: CHAPA_SECRET_KEY %s", describeSecretKey(c.ChapaSecretKey))
	if c.ChapaWebhookSecret == "" {
		log.Printf("config: WARNING CHAPA_WEBHOOK_SECRET is empty; every webhook will fail the signature check")
	}
	log.Printf("config: NOTE .env is read once at startup - restart the server after changing it")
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
