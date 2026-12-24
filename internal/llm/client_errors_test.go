package llm

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChat_RejectsUnusableResponses(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, provider, body string
		want                 string
	}{
		{"openai malformed", ProviderOpenAI, `<html>`, "decode chat response"},
		{"openai without choices", ProviderOpenAI, `{"choices":[]}`, errNoChoices.Error()},
		{"ollama malformed", ProviderOllamaCloud, `<html>`, "decode chat response"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			answer, err := New(tt.provider, srv.URL, "m", "", time.Minute).Chat(t.Context(), "prompt", 0)
			if answer != "" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Chat() = %q, %v, want error %q", answer, err, tt.want)
			}
		})
	}
}

func TestChat_ReportsStatusWhenErrorBodyIsCutOff(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("slow"))
	}))
	defer srv.Close()
	_, err := New(ProviderOpenAI, srv.URL, "m", "", time.Minute).Chat(t.Context(), "prompt", 0)
	if !errors.Is(err, errChatHTTP) || !strings.Contains(err.Error(), "429") {
		t.Errorf("error = %v, want errChatHTTP with status 429", err)
	}
}

func TestChat_ReportsRequestsThatCannotBeSent(t *testing.T) {
	t.Parallel()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for url, want := range map[string]string{closed.URL: "chat request", "http://[::1": "create chat request"} {
		if _, err := New(ProviderOpenAI, url, "m", "", time.Minute).Chat(t.Context(), "prompt", 0); err == nil ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", url, err, want)
		}
	}
}
