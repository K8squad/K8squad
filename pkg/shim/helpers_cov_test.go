package shim

import (
	"testing"
	"time"
)

// Pure-helper coverage (ISI-8006): endpoint/model classification and the
// duration parser carry branches (port match, unparseable fallback, the
// seconds-only path, unknown vendor) the engine/runner flow tests skip.
// Pinning them holds the L5 ratchet floor.

func TestOllamaEndpoint(t *testing.T) {
	cases := map[string]bool{
		"http://ollama.svc:8080": true,  // hostname match
		"http://host:11434":      true,  // default ollama port
		"http://host:8080":       false, // neither
		"ht tp://\x7fbad:11434":  true,  // unparseable => substring fallback
		"garbage":                false, // unparseable, no marker
	}
	for endpoint, want := range cases {
		if got := ollamaEndpoint(endpoint); got != want {
			t.Fatalf("ollamaEndpoint(%q) = %v, want %v", endpoint, got, want)
		}
	}
}

func TestProviderFromModel(t *testing.T) {
	cases := map[string]string{
		"claude-opus-4":  "anthropic",
		"gpt-4o":         "openai",
		"openai/o1":      "openai",
		"gemini-1.5-pro": "google",
		"llama-3-sonar":  "",
		"":               "",
	}
	for model, want := range cases {
		if got := providerFromModel(model); got != want {
			t.Fatalf("providerFromModel(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestParseDurationOrSeconds(t *testing.T) {
	if d, ok := parseDurationOrSeconds("5s"); !ok || d != 5*time.Second {
		t.Fatalf("parseDurationOrSeconds(5s) = %v,%v", d, ok)
	}
	if d, ok := parseDurationOrSeconds("30"); !ok || d != 30*time.Second {
		t.Fatalf("parseDurationOrSeconds(30) = %v,%v", d, ok)
	}
	if d, ok := parseDurationOrSeconds("nonsense"); ok || d != 0 {
		t.Fatalf("parseDurationOrSeconds(nonsense) = %v,%v, want 0,false", d, ok)
	}
}
