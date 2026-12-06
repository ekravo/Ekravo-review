package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const maxWatchRepos = 200

// handleWatch reads and replaces the repository watch list.
func (s *Server) handleWatch(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}

	switch r.Method {
	case http.MethodGet:
		watch, err := s.store.Watch(r.Context())
		if err != nil {
			s.log.Error("read watch list failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "watch failed"})
			return
		}
		watch.Repos = s.safeRepos(watch.Repos)
		writeJSON(w, http.StatusOK, watch)

	case http.MethodPut:
		var body struct {
			All   *bool    `json:"all"`
			Repos []string `json:"repos"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
			return
		}
		if body.All == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "all is required"})
			return
		}
		if len(body.Repos) > maxWatchRepos {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "too many repositories"})
			return
		}

		repos := make([]string, 0, len(body.Repos))
		for _, repo := range body.Repos {
			repo = strings.TrimSpace(repo)
			if repo == "" {
				continue
			}
			// Watch names are interpolated into authenticated GitHub API
			// paths, so reject anything that is not exactly owner/repo.
			if !config.ValidRepoName(repo) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid repository: " + repo})
				return
			}
			repos = append(repos, repo)
		}

		if err := s.store.SetWatch(r.Context(), store.Watch{All: *body.All, Repos: repos}); err != nil {
			s.log.Error("save watch list failed", "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "watch failed"})
			return
		}
		saved, err := s.store.Watch(r.Context())
		if err != nil {
			saved = store.Watch{All: *body.All, Repos: repos}
		}
		writeJSON(w, http.StatusOK, saved)

	default:
		w.Header().Set("Allow", "GET, PUT")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func (s *Server) registerWatch(mux *http.ServeMux) {
	mux.HandleFunc("/api/watch", s.protect(s.handleWatch))
}

// safeRepos drops watch-list entries that would be unsafe to put in a GitHub
// API path. A corrupted settings row must not be able to steer authenticated
// requests, so anything that fails validation is logged and ignored.
func (s *Server) safeRepos(repos []string) []string {
	out := make([]string, 0, len(repos))
	for _, repo := range repos {
		if config.ValidRepoName(repo) {
			out = append(out, repo)
			continue
		}
		s.log.Warn("ignoring invalid watch-list repository", "repo", repo)
	}
	return out
}
