package fantasypros

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errTestHTTP = errors.New("test HTTP error")

func testRequest(url string) *Request {
	return &Request{URL: url, APIKeySecret: "fp-key", MaxBytes: 1 << 10, HTTPErr: errTestHTTP, Name: "FP test"}
}

func writeKey(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fp-key"), []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FF_SECRETS_DIR", dir)
}

func TestGetJSON_SendsKeyAndLimitAndDecodes(t *testing.T) {
	writeKey(t)
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = w.Write([]byte(`{"news":["a"]}`))
	}))
	defer srv.Close()

	var out struct {
		News []string `json:"news"`
	}
	if err := GetJSON(t.Context(), srv.Client(), testRequest(srv.URL+"/news?type=x"), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.News) != 1 || out.News[0] != "a" {
		t.Errorf("decoded %+v", out)
	}
	if got.Header.Get("X-Api-Key") != "s3cret" || got.Header.Get("Accept") != "application/json" {
		t.Errorf("headers = %v", got.Header)
	}
	if q := got.URL.Query(); q.Get("limit") != "500" || q.Get("type") != "x" {
		t.Errorf("query = %v, want limit=500 added to the existing one", q)
	}
}

func TestGetJSON_Errors(t *testing.T) {
	for _, tt := range []struct {
		name, body, want string
		status           int
		wantHTTPErr      bool
	}{
		{name: "status", status: http.StatusForbidden, body: "bad key", want: "(403): bad key", wantHTTPErr: true},
		{name: "error body is capped", status: http.StatusBadGateway, body: strings.Repeat("x", 1<<20), want: "(502)", wantHTTPErr: true},
		{name: "malformed", status: http.StatusOK, body: "{", want: "decode FP test"},
		{name: "oversized", status: http.StatusOK, body: `{"a":"` + strings.Repeat("x", 2<<10) + `"}`, want: "decode FP test"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeKey(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			var out map[string]any
			err := GetJSON(t.Context(), srv.Client(), testRequest(srv.URL), &out)
			if err == nil || !strings.Contains(err.Error(), tt.want) || errors.Is(err, errTestHTTP) != tt.wantHTTPErr {
				t.Fatalf("GetJSON() error = %.200v, want %q", err, tt.want)
			}
			if len(err.Error()) > maxErrorBodyBytes+100 {
				t.Errorf("error has %d bytes", len(err.Error()))
			}
		})
	}
}

func TestGetJSON_MissingKeySendsNothing(t *testing.T) {
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request sent without an API key")
	}))
	defer srv.Close()
	err := GetJSON(t.Context(), srv.Client(), testRequest(srv.URL), new(any))
	if err == nil || !strings.Contains(err.Error(), "get FP API key") {
		t.Fatalf("GetJSON() error = %v, want the missing key", err)
	}
}

func TestGetJSON_RetriesTransientFailures(t *testing.T) {
	for status, wantRequests := range map[int]int{http.StatusServiceUnavailable: 2, http.StatusForbidden: 1} {
		writeKey(t)
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests++
			if requests == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}))
		err := GetJSON(t.Context(), srv.Client(), testRequest(srv.URL), new(any))
		srv.Close()
		if requests != wantRequests || (err == nil) != (wantRequests == 2) {
			t.Errorf("%d: %d requests and error %v, want %d requests", status, requests, err, wantRequests)
		}
	}
}
