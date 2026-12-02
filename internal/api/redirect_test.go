package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Reevit-Platform/cli/internal/config"
)

// The key travels in X-Reevit-Key, which net/http forwards across hosts on a
// redirect. These tests pin that the client stops instead.
func TestDoDoesNotFollowARedirectWithTheKey(t *testing.T) {
	var leaked atomic.Bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Reevit-Key") != "" {
			leaked.Store(true)
		}
	}))
	defer elsewhere.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+"/v1/payments", http.StatusTemporaryRedirect)
	}))
	defer apiServer.Close()

	client := New(config.Config{APIKey: "pfk_test_secret", BaseURL: apiServer.URL, Mode: "test"})

	err := client.Do(context.Background(), Request{Path: "/payments"}, nil)
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("Do() = %v, want a redirect refusal", err)
	}

	if leaked.Load() {
		t.Fatal("the API key was sent to the redirect target")
	}
}

func TestStreamDoesNotFollowARedirectWithTheKey(t *testing.T) {
	var leaked atomic.Bool

	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Reevit-Key") != "" {
			leaked.Store(true)
		}
	}))
	defer elsewhere.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusFound)
	}))
	defer apiServer.Close()

	client := New(config.Config{APIKey: "pfk_test_secret", BaseURL: apiServer.URL, Mode: "test"})

	err := client.Stream(context.Background(), "/events/stream", func(SSEEvent) {})
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("Stream() = %v, want a redirect refusal", err)
	}

	if leaked.Load() {
		t.Fatal("the API key was sent to the redirect target")
	}
}
