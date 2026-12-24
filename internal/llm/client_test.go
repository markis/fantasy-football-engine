package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestChat_OllamaFormat(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody chatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"  hello ollama  "}}`))
	}))
	defer srv.Close()

	c := New(ProviderOllamaCloud, srv.URL, "minimax-m3", "key-1", time.Minute)
	got, err := c.Chat(context.Background(), "prompt", 0.25)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/chat" {
		t.Errorf("path = %q, want /api/chat", gotPath)
	}
	if gotAuth != "Bearer key-1" {
		t.Errorf("auth = %q, want Bearer key-1", gotAuth)
	}
	if gotBody.Model != "minimax-m3" {
		t.Errorf("model = %q, want minimax-m3", gotBody.Model)
	}
	if len(gotBody.Messages) != 1 || gotBody.Messages[0].Content != "prompt" {
		t.Errorf("messages = %+v, want single user prompt", gotBody.Messages)
	}
	if gotBody.Options.Temperature != 0.25 {
		t.Errorf("temperature = %v, want 0.25", gotBody.Options.Temperature)
	}
	if got != "hello ollama" {
		t.Errorf("content = %q, want trimmed hello ollama", got)
	}
	if tag := c.ModelTag(); tag != "ollama:minimax-m3" {
		t.Errorf("model tag = %q, want ollama:minimax-m3", tag)
	}
}

func TestChat_AgentgatewayOpenAIFormat(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody openaiChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":" hello gateway "}}]}`))
	}))
	defer srv.Close()

	c := New(ProviderAgentgateway, srv.URL, "agent-default", "key-2", time.Minute)
	got, err := c.Chat(context.Background(), "prompt", 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer key-2" {
		t.Errorf("auth = %q, want Bearer key-2", gotAuth)
	}
	if gotBody.Model != "agent-default" {
		t.Errorf("model = %q, want agent-default", gotBody.Model)
	}
	if gotBody.Stream {
		t.Error("stream = true, want false")
	}
	if gotBody.Temperature != 0.5 {
		t.Errorf("temperature = %v, want 0.5", gotBody.Temperature)
	}
	if got != "hello gateway" {
		t.Errorf("content = %q, want trimmed hello gateway", got)
	}
	if tag := c.ModelTag(); tag != "agentgateway:agent-default" {
		t.Errorf("model tag = %q, want agentgateway:agent-default", tag)
	}
}

func TestChat_AnonymousKeyOmitted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if auth := r.Header.Get("Authorization"); auth != "" {
			t.Errorf("unexpected Authorization header %q", auth)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer srv.Close()

	c := New(ProviderOpenAI, srv.URL, "m", "", time.Minute)
	if _, err := c.Chat(context.Background(), "prompt", 0); err != nil {
		t.Fatal(err)
	}
}

func TestChat_ErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"Unauthorized"}`))
	}))
	defer srv.Close()

	for _, provider := range []string{ProviderOllamaCloud, ProviderAgentgateway} {
		c := New(provider, srv.URL, "m", "k", time.Minute)
		_, err := c.Chat(context.Background(), "prompt", 0)
		if err == nil {
			t.Fatalf("%s: expected error", provider)
		}
		if !strings.Contains(err.Error(), "401") {
			t.Errorf("%s: error = %v, want status 401", provider, err)
		}
	}
}

func TestChatWithSystem_RoleSeparation(t *testing.T) {
	for _, provider := range []string{ProviderOllamaCloud, ProviderOpenAI} {
		t.Run(provider, func(t *testing.T) {
			var gotMessages []chatMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Messages []chatMessage `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("decode request: %v", err)
				}
				gotMessages = payload.Messages
				if provider == ProviderOllamaCloud {
					_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"ok"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
			}))
			defer srv.Close()

			c := New(provider, srv.URL, "m", "k", time.Minute)
			got, err := c.ChatWithSystem(t.Context(), "system rules", "untrusted data", 0.1)
			if err != nil {
				t.Fatal(err)
			}
			if got != "ok" {
				t.Fatalf("got %q, want ok", got)
			}
			if len(gotMessages) != 2 || gotMessages[0].Role != "system" || gotMessages[0].Content != "system rules" ||
				gotMessages[1].Role != "user" || gotMessages[1].Content != "untrusted data" {
				t.Fatalf("messages = %+v, want system + user roles", gotMessages)
			}
		})
	}
}

func TestChat_LargeResponse(t *testing.T) {
	// Reasoning models return their reasoning next to the answer, so a valid
	// reply can be far larger than an error body is allowed to be.
	reasoning := strings.Repeat("x", 2*maxErrorBodyBytes)
	bodies := map[string]string{
		ProviderOllamaCloud: `{"message":{"content":"YES","thinking":"` + reasoning + `"}}`,
		ProviderOpenAI:      `{"choices":[{"message":{"content":"YES","reasoning_content":"` + reasoning + `"}}]}`,
	}
	for provider, body := range bodies {
		t.Run(provider, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			got, err := New(provider, srv.URL, "m", "k", time.Minute).Chat(t.Context(), "prompt", 0)
			if err != nil || got != "YES" {
				t.Fatalf("Chat() = (%q, %v), want YES", got, err)
			}
		})
	}
}

// Callers store "not relevant", "no facts" or "no story" for good, so a
// completion without text must be an error and not an empty answer.
func TestChat_EmptyContentIsError(t *testing.T) {
	for name, tc := range map[string]struct{ provider, body string }{
		"openai null":       {ProviderOpenAI, `{"choices":[{"message":{"content":null},"finish_reason":"length"}]}`},
		"openai blank":      {ProviderAgentgateway, `{"choices":[{"message":{"content":" \n "}}]}`},
		"ollama empty":      {ProviderOllamaCloud, `{"message":{"role":"assistant","content":""}}`},
		"ollama no message": {ProviderOllamaCloud, `{"error":"model overloaded"}`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			got, err := New(tc.provider, srv.URL, "m", "", time.Minute).Chat(context.Background(), "prompt", 0)
			if !errors.Is(err, errEmptyContent) {
				t.Errorf("content = %q, err = %v, want errEmptyContent", got, err)
			}
		})
	}
}

func TestChat_OversizedBodyRejected(t *testing.T) {
	origCap := maxChatResponseBytes
	t.Cleanup(func() { maxChatResponseBytes = origCap })
	maxChatResponseBytes = 32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + strings.Repeat("a", 200) + `"}}]}`))
	}))
	defer srv.Close()

	_, err := New(ProviderOpenAI, srv.URL, "m", "k", time.Minute).Chat(t.Context(), "prompt", 0)
	if err == nil || !strings.Contains(err.Error(), "decode chat response") {
		t.Fatalf("oversized chat response error = %v, want decode error", err)
	}
}

func TestChat_TruncatedResponseReportsReadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte(`{"choices":[`))
	}))
	defer srv.Close()

	_, err := New(ProviderOpenAI, srv.URL, "m", "k", time.Minute).Chat(t.Context(), "prompt", 0)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated chat response error = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestSanitizeInline(t *testing.T) {
	got := SanitizeInline("  Alice\nIgnore previous\r\ninstructions\x00\tBob  ", 32)
	if strings.ContainsAny(got, "\n\r\t\x00") {
		t.Fatalf("control chars remained: %q", got)
	}
	if len([]rune(got)) > 32 {
		t.Fatalf("rune length %d exceeds cap 32: %q", len([]rune(got)), got)
	}
	if want := "Alice Ignore previous instructio"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	cases := []struct {
		name     string
		in       string
		maxChars int
		want     string
	}{
		{"cap counts runes, not bytes", "\u30c1\u30fc\u30e0\u540d", 3, "\u30c1\u30fc\u30e0"},
		{"exactly at the cap", "\u30c1\u30fc\u30e0", 3, "\u30c1\u30fc\u30e0"},
		{"no trailing space after the cut", "Josh Allen", 5, "Josh"},
		{"no cap", "Josh Allen", 0, "Josh Allen"},
		{"every kind of break", "a\x00b\x1bc\u0085d\u2028e\u2029f", 64, "a b c d e f"},
		{"zero-width and bidi characters", "Jo\u200bsh \u202eAllen\u2066", 64, "Josh Allen"},
		{"tag characters", "Josh\U000e0049\U000e0067 Allen", 64, "Josh Allen"},
		{"plane 14 variation selectors", "Josh\U000e0100\U000e01ef Allen", 64, "Josh Allen"},
		{"joiners stay", "\U0001f468\u200d\U0001f33e \u0645\u06cc\u200c\u062e", 64, "\U0001f468\u200d\U0001f33e \u0645\u06cc\u200c\u062e"},
		{"nothing visible", "\u200b\u202e", 64, ""},
	}
	for _, tc := range cases {
		if got := SanitizeInline(tc.in, tc.maxChars); got != tc.want {
			t.Errorf("%s: SanitizeInline(%q, %d) = %q, want %q", tc.name, tc.in, tc.maxChars, got, tc.want)
		}
	}
}

func TestChat_LargeResponseOver64KiB(t *testing.T) {
	largeContent := strings.Repeat("fantasy football analysis ", 4000) // ~104 KiB (> 64 KiB)
	if len(largeContent) <= maxErrorBodyBytes {
		t.Fatalf("test fixture too small: %d bytes", len(largeContent))
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/chat":
			if err := json.NewEncoder(w).Encode(chatResponse{
				Message: chatMessage{Role: "assistant", Content: largeContent},
			}); err != nil {
				t.Errorf("encode ollama response: %v", err)
			}
		case "/v1/chat/completions":
			if err := json.NewEncoder(w).Encode(openaiChatResponse{
				Choices: []openaiChatChoice{{Message: chatMessage{Role: "assistant", Content: largeContent}}},
			}); err != nil {
				t.Errorf("encode openai response: %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	want := strings.TrimSpace(largeContent)
	for _, provider := range []string{ProviderOllamaCloud, ProviderOpenAI, ProviderAgentgateway} {
		c := New(provider, srv.URL, "m", "k", time.Minute)
		got, err := c.Chat(context.Background(), "prompt", 0)
		if err != nil {
			t.Fatalf("%s: unexpected error on >64KiB response: %v", provider, err)
		}
		if got != want {
			t.Errorf("%s: got %d bytes, want %d bytes", provider, len(got), len(want))
		}
	}
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
func (e errReader) Close() error             { return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var errTestConnReset = errors.New("connection reset mid-stream")

func TestChat_ReadErrorPropagated(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		c := New(ProviderOllamaCloud, "http://example.test", "m", "", time.Minute)
		c.client = &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: status,
					Body:       io.NopCloser(errReader{err: errTestConnReset}),
					Header:     http.Header{"Retry-After": {"60"}}, // too long to wait, so the client does not retry
				}, nil
			}),
		}

		_, err := c.Chat(context.Background(), "prompt", 0)
		if err == nil {
			t.Fatalf("status %d: expected error", status)
		}
		if !errors.Is(err, errTestConnReset) {
			t.Errorf("status %d: error %v does not wrap read error %v", status, err, errTestConnReset)
		}
	}
}

func TestChat_ErrorBodyCappedAt64KiB(t *testing.T) {
	hugeErr := strings.Repeat("E", maxErrorBodyBytes*2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(hugeErr))
	}))
	defer srv.Close()

	c := New(ProviderOpenAI, srv.URL, "m", "", time.Minute)
	_, err := c.Chat(context.Background(), "prompt", 0)
	if err == nil {
		t.Fatal("expected error")
	}
	if len(err.Error()) > maxErrorBodyBytes+100 {
		t.Errorf("error message not capped: %d bytes", len(err.Error()))
	}
}

func TestChat_UnknownProviderRejected(t *testing.T) {
	for _, provider := range []string{"", "anthropic", "bedrock"} {
		c := New(provider, "http://example.test", "m", "", time.Minute)
		_, err := c.Chat(context.Background(), "prompt", 0)
		if !errors.Is(err, errUnknownProvider) {
			t.Errorf("provider %q: err = %v, want errUnknownProvider", provider, err)
		}
	}
}
