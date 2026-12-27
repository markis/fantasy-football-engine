package llm

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// limited answers the first request with a 429 and later ones with a reply.
type limited struct{ bodies []string }

func (l *limited) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	l.bodies = append(l.bodies, string(body))
	resp := &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
		Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"hello"}}]}`)),
	}
	if len(l.bodies) == 1 {
		resp.StatusCode = http.StatusTooManyRequests
		resp.Header.Set("Retry-After", "2")
	}
	return resp, nil
}

func TestChat_RetriesRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &limited{}
		c := New(ProviderAgentgateway, "http://llm.invalid", "m", "", time.Minute)
		c.client = &http.Client{Transport: server}
		start := time.Now()
		got, err := c.Chat(t.Context(), "prompt", 0)
		if err != nil || got != "hello" {
			t.Errorf("Chat = %q, %v", got, err)
		}
		if took := time.Since(start); took != 2*time.Second {
			t.Errorf("took %v, want the 2s from Retry-After", took)
		}
		if len(server.bodies) != 2 || server.bodies[0] != server.bodies[1] {
			t.Errorf("requests %q, want the same one twice", server.bodies)
		}
	})
}
