package main

import (
	"encoding/json"
	"log"
	"net/http"
)

func main() {
	cfg := loadConfig()
	cfg.logConfigSummary()

	// The payment store writes to a JSON file next to the program.
	store, err := NewStore("payments.json")
	if err != nil {
		log.Fatalf("could not open payments file: %v", err)
	}

	app := &application{
		cfg:   cfg,
		store: store,
		chapa: NewChapaClient(cfg.ChapaSecretKey),
	}

	mux := http.NewServeMux()
	app.registerRoutes(mux)

	addr := ":" + cfg.Port
	log.Printf("chapa-payment-api listening on http://localhost:%s", cfg.Port)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}

// registerRoutes is the single place where we attach all URL paths.
func (a *application) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("POST /payments/initialize", a.handleInitialize)
	mux.HandleFunc("GET /payments/{reference}", a.handleGetPayment)
	mux.HandleFunc("POST /payments/{reference}/verify", a.handleVerifyPayment)
	mux.HandleFunc("POST /webhooks/chapa", a.handleChapaWebhook)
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
