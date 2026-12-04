package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/auth"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
)

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	if _, err := s.Policy.Resolve("", nil); err != nil {
		http.Error(w, "authorization unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) requireAccess(w http.ResponseWriter, r *http.Request) (authorization.Access, string, bool) {
	if s.Policy == nil {
		return authorization.Access{}, "", true
	}
	w.Header().Set("Cache-Control", "no-store")
	a, revision, status := s.access(auth.SessionID(r.Context()))
	if status != http.StatusOK {
		http.Error(w, http.StatusText(status), status)
	}
	return a, revision, status == http.StatusOK
}

func (s *Server) access(id string) (authorization.Access, string, int) {
	sub, groups, ok := s.Identity(id)
	if !ok {
		return authorization.Access{}, "", http.StatusUnauthorized
	}
	a, err := s.Policy.Resolve(sub, groups)
	if err != nil {
		return a, "", http.StatusServiceUnavailable
	}
	if len(a.Read) == 0 {
		return a, "", http.StatusForbidden
	}
	raw, _ := json.Marshal(a)
	sum := sha256.Sum256(append([]byte(id), raw...))
	return a, hex.EncodeToString(sum[:]), http.StatusOK
}

func (s *Server) scopedStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	a, revision, ok := s.requireAccess(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	ch := s.Hub.Subscribe(1)
	defer s.Hub.Unsubscribe(ch)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var prev model.Snapshot
	lastWrite := time.Now()
	for {
		raw := s.Hub.Snapshot()
		if prev.AccessRevision != revision || !prev.GeneratedAt.Equal(raw.GeneratedAt) {
			next := s.Projector.Snapshot(raw, a)
			next.AccessRevision = revision
			next.Analysis = s.Analyses != nil
			writeSSE(w, flusher, "snapshot", next)
			if prev.AccessRevision == revision && !prev.GeneratedAt.IsZero() {
				for _, ev := range authorization.Diff(prev, next) {
					writeSSE(w, flusher, ev.Type, ev)
				}
			}
			prev = next
			lastWrite = time.Now()
		} else if time.Since(lastWrite) >= 15*time.Second {
			_, _ = fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
			lastWrite = time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-ch:
		case <-ticker.C:
		}
		var status int
		a, revision, status = s.access(auth.SessionID(r.Context()))
		if status != http.StatusOK {
			writeSSE(w, flusher, "access.reset", status)
			return
		}
	}
}
