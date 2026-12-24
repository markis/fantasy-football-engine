package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ff-engine/internal/models"
	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// oneQBLeague is Sleeper's answer about a league that is not superflex.
const oneQBLeague = `{"roster_positions":["QB","RB","WR","FLEX"]}`

func evaluateRosterDefaultUser(t *testing.T, s *Server) any {
	t.Helper()
	props, _ := s.tools["evaluate_roster"].InputSchema[schemaProperties].(map[string]any)
	prop, _ := props[paramUserID].(map[string]any)
	return prop[schemaDefault]
}

func TestSetDefaultUserID(t *testing.T) {
	sleeperAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentTypeJSON)
		if strings.HasSuffix(r.URL.Path, "/rosters") {
			_, _ = w.Write([]byte(`[{"roster_id":1,"owner_id":"42","players":[]}]`))
			return
		}
		_, _ = w.Write([]byte(oneQBLeague))
	}))
	defer sleeperAPI.Close()

	s := New(":0", query.New(nil, nil, sleeper.New(sleeperAPI.URL)))
	if got := evaluateRosterDefaultUser(t, s); got != models.MarkisUserID {
		t.Fatalf("default user_id = %v, want the built-in owner", got)
	}

	s.SetDefaultUserID("42")
	if got := evaluateRosterDefaultUser(t, s); got != "42" {
		t.Errorf("schema default user_id = %v, want 42", got)
	}
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call",`+
		`"params":{"name":"evaluate_roster","arguments":{"league_id":"7"}}}`)
	result, _ := resp["result"].(map[string]any)
	content, _ := result[contentKey].([]any)
	entry, _ := content[0].(map[string]any)
	if text, _ := entry[textType].(string); !strings.Contains(text, `"user_id": "42"`) {
		t.Errorf("evaluate_roster without user_id answered %s, want user 42's roster", text)
	}
}
