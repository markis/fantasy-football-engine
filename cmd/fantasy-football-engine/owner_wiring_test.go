package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/models"
)

// An owner setting that run does not hand over leaves the author's account or
// leagues in place, so the daemon of another owner would work for the author.
func TestRun_FollowsConfiguredOwner(t *testing.T) {
	restoreDaemonLogger(t)
	allowSelfSIGTERM(t)
	// Every user has a league, and the author and user 42 have a team in every
	// league, so a wrong request is answered too. The ids tell who was asked for.
	mux := http.NewServeMux()
	mux.HandleFunc("/user/{user}/leagues/nfl/{season}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"league_id":"league-of-%s"}]`, r.PathValue("user"))
	})
	mux.HandleFunc("/league/{league}/rosters", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"owner_id":"%s","players":["author-in-%s"]},{"owner_id":"42","players":["42-in-%[2]s"]}]`,
			models.MarkisUserID, r.PathValue("league"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	sleeperAPI := httptest.NewServer(mux)
	t.Cleanup(sleeperAPI.Close)

	// The settings end up in the statement that contains the key.
	want := map[string][]string{
		"p.team_abbr":          {"'FantasyCalc'", "42-in-7"}, // evaluate_roster
		"r.redraft_value":      {"'FantasyCalc'", "42-in-7"}, // sync.assess_teams
		"leaguemate_signal":    {"'42'"},                     // sync.assess_leaguemates
		"INSERT INTO league (": {"'league-of-42'"},           // sync.leaguemates
	}
	received := make(map[string]chan string, len(want))
	for part := range want {
		received[part] = make(chan string, 1)
	}
	database := newDaemonDB(t, func(sql string) (daemonReply, bool) {
		for part, first := range received {
			if strings.Contains(sql, part) {
				select {
				case first <- sql:
				default: // the jobs run every second
				}
			}
		}
		return daemonReply{}, false
	})
	addr := unusedWiringAddr(t)
	path := writeDaemonConfig(t, `
server: {mcpAddr: "`+addr+`"}
database: {dsn: "`+database.dsn+`"}
sleeper: {baseUrl: "`+sleeperAPI.URL+`", userId: "42", leagues: [{id: "7", market: 1}]}
scheduler:
  jobs:
    - {name: teams, schedule: "* * * * * *", step: sync.assess_teams}
    - {name: managers, schedule: "* * * * * *", step: sync.assess_leaguemates}
    - {name: leagues, schedule: "* * * * * *", step: sync.leaguemates}
`)
	done := make(chan int, 1)
	go func() { done <- run([]string{"-config", path}) }()
	pollDaemon(t, "http://"+addr+"/healthz", done)
	t.Cleanup(func() {
		sendSelfSIGTERM(t)
		waitForExitCode(t, done)
	})

	resp, err := http.Post("http://"+addr+"/mcp", "application/json", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"evaluate_roster","arguments":{"league_id":"7"}}}`))
	if err != nil {
		t.Fatalf("call evaluate_roster: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body) // an unread answer delays the shutdown
	resp.Body.Close()

	for part, settings := range want {
		select {
		case sql := <-received[part]:
			for _, setting := range settings {
				if !strings.Contains(sql, setting) {
					t.Errorf("no %s in %s", setting, sql)
				}
			}
		case <-time.After(daemonTestTimeout):
			t.Errorf("the database never received a statement with %q", part)
		}
	}
}
