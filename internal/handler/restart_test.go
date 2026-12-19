package handler

import (
	"binance-proxy/internal/service"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
)

func TestRestartAccess(t *testing.T) {
	useProxyTestTransport(t, func(req *http.Request) (*http.Response, error) {
		t.Error("restart request reached upstream")
		return &http.Response{Request: req, StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	var logs bytes.Buffer
	output, level := log.StandardLogger().Out, log.GetLevel()
	log.SetOutput(&logs)
	log.SetLevel(log.TraceLevel)
	t.Cleanup(func() {
		log.SetLevel(level)
		log.SetOutput(output)
	})

	const token = "fake-restart-secret"
	valid := []string{"Bearer " + token}
	enabled := NewRestart(token)
	for _, tc := range []struct {
		name, method, path string
		restart            *Restart
		auth               []string
		want               int
	}{
		{"default", "POST", "/restart", nil, valid, http.StatusNotFound},
		{"empty", "POST", "/restart", NewRestart(""), valid, http.StatusNotFound},
		{"blank", "POST", "/restart", NewRestart("   "), valid, http.StatusNotFound},
		{"trailing slash", "POST", "/restart/", enabled, valid, http.StatusNotFound},
		{"nested path", "POST", "/restart/other", enabled, valid, http.StatusNotFound},
		{"get", "GET", "/restart", enabled, valid, http.StatusMethodNotAllowed},
		{"missing", "POST", "/restart", enabled, nil, http.StatusUnauthorized},
		{"query only", "POST", "/restart?token=" + token, enabled, nil, http.StatusUnauthorized},
		{"wrong scheme", "POST", "/restart", enabled, []string{"Basic " + token}, http.StatusUnauthorized},
		{"wrong token", "POST", "/restart", enabled, []string{"Bearer invalid-secret"}, http.StatusUnauthorized},
		{"duplicate", "POST", "/restart", enabled, []string{valid[0], valid[0]}, http.StatusUnauthorized},
		{"authorized", "POST", "/restart", NewRestart(token), valid, http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			h := &Handler{ctx: context.Background(), class: service.SPOT, restart: tc.restart}
			req := httptest.NewRequest(tc.method, tc.path, nil)
			for _, value := range tc.auth {
				req.Header.Add("Authorization", value)
			}
			w := httptest.NewRecorder()
			h.Router(w, req)
			if w.Code != tc.want {
				t.Fatalf("HTTP %d, want %d", w.Code, tc.want)
			}
			if w.Code == http.StatusMethodNotAllowed && w.Header().Get("Allow") != http.MethodPost {
				t.Error("expected Allow: POST")
			}
			if w.Code == http.StatusUnauthorized && !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Bearer") {
				t.Error("expected a Bearer challenge")
			}
			if tc.restart != nil {
				select {
				case <-tc.restart.Requested():
					if tc.want != http.StatusAccepted {
						t.Fatal("denied request signaled a restart")
					}
				default:
					if tc.want == http.StatusAccepted {
						t.Fatal("accepted request did not signal a restart")
					}
				}
			}
			result := fmt.Sprint(w.Header(), w.Body, logs.String())
			if strings.Contains(result, token) || strings.Contains(result, "invalid-secret") {
				t.Error("credential exposed in response or logs")
			}
		})
	}
}
