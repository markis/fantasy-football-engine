package sleeper

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"ff-engine/internal/telemetry"
)

// A job can wait minutes for Sleeper. An MCP tool that asks for the same at that
// moment must not be held up by it.
func TestClient_ToolDoesNotJoinPatientFetch(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			close(arrived)
			<-release
		}
		_, _ = w.Write([]byte(`{"week":5,"season":"2026","season_type":"regular"}`))
	}))
	defer server.Close()
	client := New(server.URL)
	job := make(chan error, 1)
	go func() {
		_, err := client.GetNFLState(telemetry.WithPatience(t.Context()))
		job <- err
	}()
	<-arrived

	tool := make(chan error, 1)
	go func() {
		_, err := client.GetNFLState(t.Context())
		tool <- err
	}()
	select {
	case err := <-tool:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the tool waits for the job's request")
	}
	close(release)
	if err := <-job; err != nil {
		t.Error(err)
	}
}
