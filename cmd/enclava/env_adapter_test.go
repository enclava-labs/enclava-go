package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"enclava-go/internal/config"
)

// The env provider and the seeded endpoint record share one URL contract:
// the configured value is an origin (the documented ".../v1" form included)
// and the API lives under /v1. Real OpenAI-compatible servers (vLLM, Ollama)
// serve only /v1/models; startup model discovery against them must succeed,
// and the record must not double the /v1 its transport adds.
func TestEnvProviderURLContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"nomic-embed-text:latest","object":"model"}]}`))
	}))
	defer srv.Close()

	for _, configured := range []string{srv.URL, srv.URL + "/v1/"} {
		models, err := envAdapter(configured, "key", 5*time.Second, "openai_compatible").ListModels(context.Background())
		if err != nil {
			t.Fatalf("env model discovery with base %q: %v", configured, err)
		}
		if len(models.Data) != 1 || models.Data[0].ID != "nomic-embed-text:latest" {
			t.Fatalf("base %q: models = %+v", configured, models.Data)
		}
		record := runtimeProviderConfig(config.Config{Provider: "openai_compatible", OpenAICompatibleBaseURL: configured})
		if record.BaseOrigin != srv.URL {
			t.Fatalf("base %q: endpoint record origin = %q, want %q", configured, record.BaseOrigin, srv.URL)
		}
	}
}

// The PRIVATEMODE_* values stand in for the OPENAI_COMPATIBLE_* pair only as
// a whole. With one half set explicitly — a router key next to a leftover
// PRIVATEMODE_BASE_URL, or the reverse — the key must never be paired with
// the other provider's origin: startup fails instead.
func TestOpenAICompatibleFallbackNeverMixesProviders(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://enclava:enclava@localhost:5432/enclava")
	t.Setenv("INFERENCE_PROVIDER", "openai_compatible")
	t.Setenv("PRIVATEMODE_BASE_URL", "https://privatemode.example.com/v1")
	t.Setenv("PRIVATEMODE_API_KEY", "pm-key")
	for _, tc := range []struct {
		baseURL, apiKey  string
		wantURL, wantKey string
		wantErr          string
	}{
		{baseURL: "https://router.example.com/v1", apiKey: "router-key", wantURL: "https://router.example.com/v1", wantKey: "router-key"},
		{wantURL: "https://privatemode.example.com/v1", wantKey: "pm-key"},
		{baseURL: "https://router.example.com/v1", wantErr: "OPENAI_COMPATIBLE_API_KEY is required"},
		{apiKey: "router-key", wantErr: "OPENAI_COMPATIBLE_BASE_URL is required"},
	} {
		t.Setenv("OPENAI_COMPATIBLE_BASE_URL", tc.baseURL)
		t.Setenv("OPENAI_COMPATIBLE_API_KEY", tc.apiKey)
		cfg, err := config.Load()
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("base %q key %q: Load error = %v, want %q", tc.baseURL, tc.apiKey, err, tc.wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("base %q key %q: Load: %v", tc.baseURL, tc.apiKey, err)
		}
		if cfg.OpenAICompatibleBaseURL != tc.wantURL || cfg.OpenAICompatibleAPIKey != tc.wantKey {
			t.Fatalf("base %q key %q: provider = %q with key %q, want %q with %q",
				tc.baseURL, tc.apiKey, cfg.OpenAICompatibleBaseURL, cfg.OpenAICompatibleAPIKey, tc.wantURL, tc.wantKey)
		}
	}
}
