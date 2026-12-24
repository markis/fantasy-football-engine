// Package fantasypros holds the HTTP call shared by every reader of the
// FantasyPros API: the news pipeline and the rankings and injuries syncs.
package fantasypros

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"ff-engine/internal/config"
	"ff-engine/internal/telemetry"
)

// maxErrorBodyBytes caps how much of a non-200 response body is read for
// the error message — error paths must not become unbounded allocations.
const maxErrorBodyBytes = 64 << 10 // 64 KiB

// Request describes one GET request to a FantasyPros API endpoint.
type Request struct {
	URL          string
	APIKeySecret string // name of the secret file that holds the API key
	MaxBytes     int64  // cap on how much of a 200 OK body is decoded
	HTTPErr      error  // sentinel wrapped for a non-200 response
	Name         string // what is fetched, for error messages, e.g. "FP news"
}

// GetJSON issues an authenticated GET request and decodes the JSON response
// into out. Transient failures are retried.
func GetJSON(ctx context.Context, client *http.Client, r *Request, out any) error {
	apiKey, err := config.ReadSecret(r.APIKeySecret)
	if err != nil {
		return fmt.Errorf("get FP API key: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, http.NoBody)
	if err != nil {
		return fmt.Errorf("build %s request: %w", r.Name, err)
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Accept", "application/json")
	q := req.URL.Query()
	q.Add("limit", "500")
	req.URL.RawQuery = q.Encode()

	resp, err := telemetry.DoWithRetry(client, req)
	if err != nil {
		return fmt.Errorf("%s request: %w", r.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if readErr != nil {
			return fmt.Errorf("%w (%d): read body failed: %w", r.HTTPErr, resp.StatusCode, readErr)
		}
		return fmt.Errorf("%w (%d): %s", r.HTTPErr, resp.StatusCode, string(body))
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, r.MaxBytes)).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", r.Name, err)
	}
	return nil
}
