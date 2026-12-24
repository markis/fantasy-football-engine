package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/config"
)

func TestRunHealthCheck_ExitCode(t *testing.T) {
	for name, tc := range map[string]struct{ status, want int }{
		"ready":     {http.StatusOK, 0},
		"not ready": {http.StatusServiceUnavailable, 1},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/readyz" {
					t.Errorf("probed %s, want /readyz", r.URL.Path)
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()
			if got := runHealthCheck([]string{"-addr", strings.TrimPrefix(server.URL, "http://")}); got != tc.want {
				t.Errorf("exit code = %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		addr := strings.TrimPrefix(server.URL, "http://")
		server.Close()
		if got := runHealthCheck([]string{"-addr", addr}); got != 1 {
			t.Errorf("exit code = %d, want 1", got)
		}
	})
}

// An empty pattern is part of every URL and would hide all news.
func TestEvergreenPatterns_DropsEmptyOnes(t *testing.T) {
	got := evergreenPatterns([]config.EvergreenPattern{{Pattern: "/tracker"}, {}, {Pattern: "/live-blog"}})
	if want := []string{"/tracker", "/live-blog"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
