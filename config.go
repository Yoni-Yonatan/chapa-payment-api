package main

import (
	"bufio"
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

// loadConfig reads ".env" (if present) and then the environment.
func loadConfig() Config {
	loadDotEnv(".env")

	return Config{
		Port:               getenvDefault("PORT", "3000"),
		ChapaSecretKey:     os.Getenv("CHAPA_SECRET_KEY"),
		ChapaWebhookSecret: os.Getenv("CHAPA_WEBHOOK_SECRET"),
	}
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

// getenvDefault returns the environment value for key, or fallback if empty.
func getenvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
