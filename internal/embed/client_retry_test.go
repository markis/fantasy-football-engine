package embed

import (
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// outage answers the first requests with a 503 and later ones with body.
type outage struct {
	failures int
	requests int
	body     string
}

func (o *outage) RoundTrip(req *http.Request) (*http.Response, error) {
	o.requests++
	status, body := http.StatusOK, o.body
	if o.requests <= o.failures {
		status, body = http.StatusServiceUnavailable, "loading model"
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func TestEmbedBatch_RetriesShortOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &outage{failures: 2, body: `{"data":[{"embedding":[1]}]}`}
		c := New("http://embed.invalid", "m")
		c.client = &http.Client{Transport: server}
		start := time.Now()
		vecs, err := c.EmbedBatch(t.Context(), []string{"a"})
		if err != nil || !reflect.DeepEqual(vecs, [][]float32{{1}}) {
			t.Errorf("EmbedBatch = %v, %v", vecs, err)
		}
		if took := time.Since(start); server.requests != 3 || took != 3*time.Second {
			t.Errorf("%d requests in %v, want 3 in 3s", server.requests, took)
		}
	})
}

// A vector stored with the wrong text cannot be told from a right one later.
func TestEmbedBatch_ChecksResponse(t *testing.T) {
	cases := []struct {
		name, body string
		want       [][]float32
		wantErr    error
	}{
		{"in order", `[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]}]`, [][]float32{{1}, {2}}, nil},
		{"out of order", `[{"index":1,"embedding":[2]},{"index":0,"embedding":[1]}]`, [][]float32{{1}, {2}}, nil},
		{"no index", `[{"embedding":[1]},{"embedding":[2]}]`, [][]float32{{1}, {2}}, nil},
		{"too few", `[{"index":0,"embedding":[1]}]`, nil, errEmbedMismatch},
		{"too many", `[{"index":0,"embedding":[1]},{"index":1,"embedding":[2]},{"index":2,"embedding":[3]}]`, nil, errEmbedMismatch},
		{"same index twice", `[{"index":0,"embedding":[1]},{"index":0,"embedding":[2]}]`, nil, errEmbedMismatch},
		{"index too high", `[{"index":0,"embedding":[1]},{"index":2,"embedding":[2]}]`, nil, errEmbedMismatch},
		{"negative index", `[{"index":0,"embedding":[1]},{"index":-1,"embedding":[2]}]`, nil, errEmbedMismatch},
		{"empty vector", `[{"index":0,"embedding":[1]},{"index":1,"embedding":[]}]`, nil, errEmptyEmbedResponse},
		{"no vectors", `[]`, nil, errEmptyEmbedResponse},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New("http://embed.invalid", "m")
			c.client = &http.Client{Transport: &outage{body: `{"data":` + tc.body + `}`}}
			vecs, err := c.EmbedBatch(t.Context(), []string{"a", "b"})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Errorf("error = %v, want %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(vecs, tc.want) {
				t.Errorf("vectors = %v, want %v", vecs, tc.want)
			}
		})
	}
}
