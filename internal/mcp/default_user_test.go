package mcp

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"ff-engine/internal/query"
	"ff-engine/internal/sleeper"
)

// oneQBLeague is Sleeper's answer about a league that is not superflex.
const oneQBLeague = `{"roster_positions":["QB","RB","WR","FLEX"]}`

func evaluateRosterDefaultUser(t *testing.T, s *Server) any {
	t.Helper()
	props, _ := listedSchema(t, s, "evaluate_roster")[schemaProperties].(map[string]any)
	prop, _ := props[paramUserID].(map[string]any)
	return prop[schemaDefault]
}

func TestDefaultUserID(t *testing.T) {
	sleeperAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentTypeJSON)
		if strings.HasSuffix(r.URL.Path, "/rosters") {
			_, _ = w.Write([]byte(`[{"roster_id":1,"owner_id":"42","players":[]}]`))
			return
		}
		_, _ = w.Write([]byte(oneQBLeague))
	}))
	defer sleeperAPI.Close()

	service := query.New(newRowlessPool(t, func(string) {}), nil, sleeper.New(sleeperAPI.URL))
	s := New(":0", service, &Config{})
	if got := evaluateRosterDefaultUser(t, s); got != nil {
		t.Fatalf("default user_id = %v, want nil without a default user", got)
	}
	req, _ := listedSchema(t, s, "evaluate_roster")[schemaRequired].([]any)
	if !slices.Contains(req, any(paramUserID)) {
		t.Fatalf("required = %v, want %s required when no default user is configured", req, paramUserID)
	}

	s = New(":0", service, &Config{DefaultUserID: "42"})
	if got := evaluateRosterDefaultUser(t, s); got != "42" {
		t.Errorf("schema default user_id = %v, want 42", got)
	}
	req, _ = listedSchema(t, s, "evaluate_roster")[schemaRequired].([]any)
	if slices.Contains(req, any(paramUserID)) {
		t.Errorf("required = %v, want %s optional once a default user is configured", req, paramUserID)
	}
	study, _ := listedSchema(t, s, "get_study_material")[schemaProperties].(map[string]any)
	user, _ := study[paramUserID].(map[string]any)
	rosters, _ := study["include_roster_context"].(map[string]any)
	if user[schemaDefault] != "42" || rosters[schemaDefault] != true {
		t.Errorf("get_study_material: default user_id = %v, include_roster_context = %v, want 42 and true",
			user[schemaDefault], rosters[schemaDefault])
	}
	resp := postMCP(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call",`+
		`"params":{"name":"evaluate_roster","arguments":{"league_id":"7"}}}`)
	result, _ := resp["result"].(map[string]any)
	content, _ := result[contentKey].([]any)
	entry, _ := content[0].(map[string]any)
	if text, _ := entry[textType].(string); !strings.Contains(text, `"user_id":"42"`) {
		t.Errorf("evaluate_roster without user_id answered %s, want user 42's roster", text)
	}
}
