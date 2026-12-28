package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"strings"
	"time"
)

func main() {
	// Maintenance modes that need the database but not the Chapa keys, so they
	// are usable at deploy time and before the server ever runs:
	//
	//	go run . -migrate
	//	go run . -import-json payments.json
	//
	// Without either flag this is the normal API server.
	migrateOnly := flag.Bool("migrate", false, "apply pending database migrations and exit")
	importPath := flag.String("import-json", "", "import this old payments JSON file into PostgreSQL and exit")
	flag.Parse()

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}

	if *migrateOnly || *importPath != "" {
		if err := runDatabaseCommand(cfg, *migrateOnly, *importPath); err != nil {
			log.Fatalf("%s", ScrubSecrets(err.Error(), cfg.DatabaseURL))
		}
		return
	}

	// Fail fast: never start a server that cannot be reached safely. A missing
	// LOCAL_API_TOKEN would leave the money-moving routes open, and a missing
	// webhook secret would make every webhook signature forgeable.
	if err := cfg.validate(); err != nil {
		log.Fatalf("refusing to start: %v", err)
	}
	cfg.logConfigSummary()

	// Payments and payouts are stored in PostgreSQL. Open the pool and prove the
	// database answers BEFORE we listen: a server that cannot reach its database
	// could only fail every request, so it refuses to start instead. (The
	// connect attempt itself is limited by dbConnectTimeout.)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		// ScrubSecrets: the driver may quote the connection string (password
		// included) in its error. That must never reach the log.
		log.Fatalf("refusing to start: database is unreachable: %s",
			ScrubSecrets(err.Error(), cfg.DatabaseURL))
	}
	defer pool.Close()
	log.Printf("database: connected to %s", DatabaseTarget(cfg.DatabaseURL))

	// Apply the migrations this binary carries. Safe on every start: applied
	// files are recorded in schema_migrations, and an advisory lock stops two
	// servers starting together from doing the same work twice.
	applied, err := RunMigrations(ctx, pool)
	if err != nil {
		log.Fatalf("refusing to start: database is not usable: %s",
			ScrubSecrets(err.Error(), cfg.DatabaseURL))
	}
	if applied > 0 {
		log.Printf("database: applied %d migration(s)", applied)
	} else {
		log.Printf("database: schema is up to date")
	}

	app := &application{
		cfg:     cfg,
		store:   NewPostgresPayments(pool),
		payouts: NewPostgresPayouts(pool),
		chapa:   NewChapaClient(cfg.ChapaSecretKey),
	}

	mux := http.NewServeMux()
	app.registerRoutes(mux)

	addr := cfg.Host + ":" + cfg.Port
	log.Printf("chapa-payment-api listening on http://%s", addr)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}

// registerRoutes is the single place where we attach all URL paths.
//
// Every API route is wrapped in requireToken, so it needs
// "Authorization: Bearer <LOCAL_API_TOKEN>". The Chapa webhook is the ONE
// exception: Chapa does not know our token, so it authenticates with its HMAC
// signature instead (see handleChapaWebhook).
func (a *application) registerRoutes(mux *http.ServeMux) {
	// Liveness only: reveals nothing, so it stays open.
	mux.HandleFunc("GET /health", handleHealth)

	// Hosted checkout: send the customer to Chapa's page.
	mux.HandleFunc("POST /payments/initialize", a.requireToken(a.handleInitialize))
	mux.HandleFunc("GET /payments/{reference}", a.requireToken(a.handleGetPayment))
	mux.HandleFunc("POST /payments/{reference}/verify", a.requireToken(a.handleVerifyPayment))

	// Direct charge: collect the payment in our own UI.
	mux.HandleFunc("GET /charges/methods", a.requireToken(a.handleListMethods))
	mux.HandleFunc("POST /charges", a.requireToken(a.handleCreateCharge))
	mux.HandleFunc("POST /charges/{reference}/authorize", a.requireToken(a.handleAuthorizeCharge))

	// Payouts: send money out of our Chapa balance.
	//
	// The more specific patterns are registered first for readability only; Go's
	// router picks the most specific match regardless of the order they are
	// added in.
	mux.HandleFunc("GET /banks", a.requireToken(a.handleListBanks))
	mux.HandleFunc("GET /balance", a.requireToken(a.handleBalance))
	mux.HandleFunc("POST /payouts/bulk", a.requireToken(a.handleCreateBulkPayout))
	mux.HandleFunc("POST /payouts", a.requireToken(a.handleCreatePayout))
	mux.HandleFunc("GET /payouts/{reference}", a.requireToken(a.handleGetPayout))
	mux.HandleFunc("POST /payouts/{reference}/verify", a.requireToken(a.handleVerifyPayout))

	// The webhook is authenticated by its signature, NOT by our token.
	mux.HandleFunc("POST /webhooks/chapa", a.handleChapaWebhook)
}

// requireToken guards a handler: the caller must present our own API token as
// "Authorization: Bearer <LOCAL_API_TOKEN>". Anyone who can reach the port is NOT
// automatically trusted. The Chapa webhook is deliberately not wrapped in this.
func (a *application) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !tokenMatches(a.cfg.LocalAPIToken, r.Header.Get("Authorization")) {
			writeError(w, http.StatusUnauthorized, "missing or invalid API token")
			return
		}
		next(w, r)
	}
}

// tokenMatches reports whether header carries exactly bearerToken.
//
// The comparison uses subtle.ConstantTimeCompare, so a caller cannot learn the
// token one byte at a time from how long the check takes. An empty configured
// token never matches, so a misconfigured server (no token) refuses everyone
// rather than accepting everyone.
func tokenMatches(bearerToken, header string) bool {
	const prefix = "Bearer "
	if bearerToken == "" || !strings.HasPrefix(header, prefix) {
		return false
	}
	got := strings.TrimSpace(header[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(bearerToken)) == 1
}

// handleHealth is a tiny liveness check so we can confirm the server is up.
func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// writeJSON is a small helper used by every handler to send JSON replies.
func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
