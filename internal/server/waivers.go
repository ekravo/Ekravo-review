package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// handleWaivers serves POST /api/waivers: a maintainer accepts one finding
// fingerprint. The waiver is stored durably and every matching finding is
// marked waived, so it stops blocking the verdict and auto-merge until the
// waiver is deleted or expires.
func (s *Server) handleWaivers(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	var body struct {
		Fingerprint string `json:"fingerprint"`
		Reason      string `json:"reason"`
		CreatedBy   string `json:"created_by"`
		ExpiresAt   string `json:"expires_at"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	body.Fingerprint = strings.TrimSpace(body.Fingerprint)
	if body.Fingerprint == "" || len(body.Fingerprint) > 256 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "fingerprint is required"})
		return
	}

	wv := store.Waiver{
		Fingerprint: body.Fingerprint,
		Reason:      body.Reason,
		CreatedBy:   body.CreatedBy,
	}
	if raw := strings.TrimSpace(body.ExpiresAt); raw != "" {
		expires, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expires_at must be RFC3339"})
			return
		}
		wv.ExpiresAt = &expires
	}

	saved, err := s.store.CreateWaiver(r.Context(), wv)
	if err != nil {
		s.log.Warn("could not create waiver", "fingerprint", body.Fingerprint, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not create waiver"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"waiver": saved})
}

// handleWaiver serves DELETE /api/waivers/{fingerprint}. Removing a waiver
// reopens the finding immediately, so the defect blocks again.
func (s *Server) handleWaiver(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	raw := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/waivers/"), "/")
	fingerprint, err := url.PathUnescape(raw)
	if err != nil || strings.TrimSpace(fingerprint) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid fingerprint"})
		return
	}
	ok, err := s.store.DeleteWaiver(r.Context(), fingerprint)
	if err != nil {
		s.log.Warn("could not delete waiver", "fingerprint", fingerprint, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "delete failed"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
