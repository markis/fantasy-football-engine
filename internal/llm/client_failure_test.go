package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestChat_UnreadableAnswerIsError(t *testing.T) {
	for name, tc := range map[string]struct {
		provider, body string
		noChoices      bool
	}{
		"openai cut off":    {provider: ProviderOpenAI, body: `{"choices":[{"message":{"content":"YE`},
		"openai no choices": {provider: ProviderAgentgateway, body: `{"choices":[]}`, noChoices: true},
		"ollama cut off":    {provider: ProviderOllamaCloud, body: `{"message":{"content":"YE`},
		"ollama HTML":       {provider: ProviderOllamaCloud, body: `<html>gateway login</html>`},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			got, err := New(tc.provider, server.URL, "m", "", time.Minute).Chat(t.Context(), "prompt", 0)
			if err == nil || got != "" {
				t.Fatalf("got %q with error %v, want only an error", got, err)
			}
			if errors.Is(err, errNoChoices) != tc.noChoices {
				t.Errorf("error = %v, errNoChoices expected: %v", err, tc.noChoices)
			}
			if _, isSyntaxErr := errors.AsType[*json.SyntaxError](err); isSyntaxErr == tc.noChoices {
				t.Errorf("error = %v, JSON error expected: %v", err, !tc.noChoices)
			}
		})
	}
}

func TestChat_RequestCannotBeSent(t *testing.T) {
	aborting := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer aborting.Close()
	for name, url := range map[string]string{"connection breaks": aborting.URL, "invalid URL": "http://bad host"} {
		t.Run(name, func(t *testing.T) {
			if got, err := New(ProviderOpenAI, url, "m", "", time.Minute).Chat(t.Context(), "prompt", 0); err == nil {
				t.Errorf("got %q, want an error", got)
			}
		})
	}
}

// Config values come from people: case, spaces and a trailing slash are fine.
func TestNew_NormalizesConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"YES"}}]}`)
	}))
	defer server.Close()
	client := New(" OpenAI ", server.URL+"/", "gpt", "", time.Minute)
	if got, err := client.Chat(t.Context(), "prompt", 0); err != nil || got != "YES" {
		t.Errorf("got %q with error %v", got, err)
	}
	if got := client.ModelTag(); got != "openai:gpt" {
		t.Errorf("model tag = %q, want openai:gpt", got)
	}
}
