package main

import (
	"encoding/json"
	"log"
	"net/http"
)

func main() {
	cfg := loadConfig()

	mux := http.NewServeMux()
	registerRoutes(mux)

	addr := ":" + cfg.Port
	log.Printf("chapa-payment-api listening on http://localhost:%s", cfg.Port)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}

// registerRoutes is the single place where we attach all URL paths.
// Later steps add the payment and webhook routes here.
func registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", handleHealth)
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
