package sync

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"ff-engine/internal/models"
)

// shortOutage answers the first request with a 503 and later ones with body.
type shortOutage struct {
	requests int
	body     string
}

func (o *shortOutage) RoundTrip(req *http.Request) (*http.Response, error) {
	o.requests++
	status, body := http.StatusOK, o.body
	if o.requests == 1 {
		status, body = http.StatusServiceUnavailable, "down"
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestSourcesRetryShortOutage(t *testing.T) {
	cfg := fpTestConfig(t, "key")
	for name, fetch := range map[string]func(*testing.T, *http.Client) error{
		"Dynasty Daddy": func(t *testing.T, client *http.Client) error {
			t.Helper()
			_, err := (&RankingsSyncer{client: client}).fetchRankingsData(t.Context(), 14)
			return err
		},
		"FantasyCalc": func(t *testing.T, client *http.Client) error {
			t.Helper()
			_, err := (&FantasyCalcSyncer{client: client}).fetchFantasyCalcData(t.Context(), models.FormatCombos[0])
			return err
		},
		"FantasyPros rankings": func(t *testing.T, client *http.Client) error {
			t.Helper()
			_, err := (&FPRankingsSyncer{client: client, cfg: cfg}).fetchFPRankingsData(t.Context())
			return err
		},
		"FantasyPros injuries": func(t *testing.T, client *http.Client) error {
			t.Helper()
			_, err := (&FPInjuriesSyncer{client: client, cfg: cfg}).fetchFPInjuriesData(t.Context())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := &shortOutage{body: `[]`}
				if strings.HasPrefix(name, "FantasyPros") {
					source.body = `{}`
				}
				start := time.Now()
				if err := fetch(t, &http.Client{Transport: source}); err != nil {
					t.Errorf("error = %v, want none", err)
				}
				if took := time.Since(start); source.requests != 2 || took != time.Second {
					t.Errorf("%d requests in %v, want 2 in 1s", source.requests, took)
				}
			})
		})
	}
}
