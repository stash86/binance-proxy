package handler

import (
	"crypto/subtle"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Restart is shared by all listeners. Only main owns the shutdown sequence.
type Restart struct {
	token     string
	requested chan struct{}
	once      sync.Once
}

func NewRestart(token string) *Restart {
	return &Restart{token: strings.TrimSpace(token), requested: make(chan struct{})}
}

func (s *Restart) Requested() <-chan struct{} {
	return s.requested
}

func (s *Restart) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s == nil || s.token == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}

	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 ||
		subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer realm="restart"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, `{"status":"restart_requested"}`)
	s.once.Do(func() { close(s.requested) })
}
