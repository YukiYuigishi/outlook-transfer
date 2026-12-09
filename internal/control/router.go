// Package control exposes read-only transfer status for local apoke requests.
package control

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/yukiyuigishi/outlook-transfer/internal/service"
)

type StatusReader func(context.Context) (service.Status, error)

func NewRouter(readStatus StatusReader) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		if readStatus != nil {
			status, err := readStatus(r.Context())
			if err == nil {
				respond(w, http.StatusOK, status)
				return
			}
		}
		respond(w, http.StatusServiceUnavailable, map[string]string{"error": "transfer status unavailable"})
	})
	return mux
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
