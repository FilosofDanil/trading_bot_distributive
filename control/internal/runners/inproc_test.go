package runners

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestInProcessClientCallsTheHandlerInMemory(t *testing.T) {
	var gotToken, gotBody string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Control-Token")
		_ = json.NewEncoder(w).Encode(map[string]any{"runner": "x", "version": "1"})
	})
	mux.HandleFunc("POST /v1/strategies/{id}/pause", func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		gotBody = r.PathValue("id") + ":" + in["reason"].(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"strategy": map[string]any{"id": r.PathValue("id"), "desired": "paused"}})
	})
	mux.HandleFunc("GET /v1/strategies", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "starting"})
	})
	c := NewInProcess("bounce", mux, "tok")
	ctx := context.Background()
	h, err := c.Health(ctx)
	if err != nil || h.Runner != "x" || gotToken != "tok" {
		t.Fatalf("health %+v %v token %q", h, err, gotToken)
	}
	s, err := c.Pause(ctx, "bounce.density", 7)
	if err != nil || s.Desired != "paused" || gotBody != "bounce.density:tg" {
		t.Fatalf("pause %+v %v body %q", s, err, gotBody)
	}
	_, err = c.Strategies(ctx)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 503 || he.Msg != "starting" {
		t.Fatalf("want HTTP 503 starting, got %v", err)
	}
}

func TestInProcessTimeoutAndPanic(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) { <-release })
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) { panic("x") })
	c := NewInProcess("r", mux, "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.do(ctx, http.MethodGet, "/slow", nil, nil); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("want a timeout, got %v after %s", err, time.Since(start))
	}
	err := c.do(context.Background(), http.MethodGet, "/boom", nil, nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 500 {
		t.Fatalf("want HTTP 500, got %v", err)
	}
}
