package embed

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbed_EmptyDataIsAnError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	if vec, err := New(srv.URL, "m").Embed(t.Context(), "text"); !errors.Is(err, errEmptyEmbedResponse) {
		t.Errorf("Embed() = %v, %v, want errEmptyEmbedResponse", vec, err)
	}
}

// contextLimitServer rejects every input longer than limit bytes the way
// llama-server does, and records the size of the inputs it got one at a time.
func contextLimitServer(t *testing.T, limit int, sizes *[]int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if len(req.Input) == 1 {
			*sizes = append(*sizes, len(req.Input[0]))
		}
		for _, input := range req.Input {
			if len(input) > limit {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"type":"exceed_context_size_error"}}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1]}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEmbed_StopsShrinkingAtTheFloor(t *testing.T) {
	t.Parallel()
	var sizes []int
	srv := contextLimitServer(t, 0, &sizes)
	_, err := New(srv.URL, "m").Embed(t.Context(), strings.Repeat("a", 4*minEmbedChars))
	if !errors.Is(err, errEmbedContextSize) {
		t.Errorf("error = %v, want errEmbedContextSize", err)
	}
	if len(sizes) != 3 || sizes[2] != minEmbedChars {
		t.Errorf("tried sizes %v, want 256, 128 and 64", sizes)
	}
}

func TestEmbedBatch_FailsWhenOneTextCannotBeEmbedded(t *testing.T) {
	t.Parallel()
	var sizes []int
	srv := contextLimitServer(t, 10, &sizes)
	vecs, err := New(srv.URL, "m").EmbedBatch(t.Context(), []string{"short", strings.Repeat("a", 200)})
	if !errors.Is(err, errEmbedContextSize) || vecs != nil {
		t.Errorf("EmbedBatch() = %v, %v, want errEmbedContextSize", vecs, err)
	}
}

func TestEmbedBatch_ReportsFailures(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body, want string
		status           int
	}{
		{"server error", "down", "(500): down", http.StatusInternalServerError},
		{"starting", "loading model", "(503): loading model", http.StatusServiceUnavailable},
		{"busy", "slow down", "(429): slow down", http.StatusTooManyRequests},
		{"other bad request", "bad model", "(400): bad model", http.StatusBadRequest},
		{"malformed", "<html>", "decode embed response", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			_, err := New(srv.URL, "m").EmbedBatch(t.Context(), []string{"a", "b"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
			wantUnavailable := tt.status == http.StatusServiceUnavailable || tt.status == http.StatusTooManyRequests
			if errors.Is(err, ErrUnavailable) != wantUnavailable {
				t.Errorf("error = %v, want ErrUnavailable: %v", err, wantUnavailable)
			}
			if requests != 1 {
				t.Errorf("%d requests, want 1", requests)
			}
		})
	}
}

func TestEmbed_ReportsRequestsThatCannotBeSent(t *testing.T) {
	t.Parallel()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for url, want := range map[string]string{closed.URL: "embed request", "http://[::1": "create embed request"} {
		_, err := New(url, "m").Embed(t.Context(), "text")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", url, err, want)
		}
		if errors.Is(err, ErrUnavailable) != (url == closed.URL) {
			t.Errorf("%s: error = %v, want ErrUnavailable only for the server that is down", url, err)
		}
	}
}
