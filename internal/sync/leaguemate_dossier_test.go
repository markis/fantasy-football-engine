package sync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/llm"
)

// dossierModel answers every chat request with status and answer, and stores
// the user prompt.
func dossierModel(t *testing.T, status int, answer string, prompt *string) *llm.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []map[string]string `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("request %+v (%v), want a system and a user message", req, err)
			return
		}
		if req.Messages[0]["content"] != dossierSystemPrompt {
			t.Errorf("system prompt = %q", req.Messages[0]["content"])
		}
		*prompt = req.Messages[1]["content"]
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		}
		w.WriteHeader(status)
		content, err := json.Marshal(answer)
		if err != nil {
			t.Errorf("encode answer: %v", err)
		}
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, content)
	}))
	t.Cleanup(server.Close)
	return llm.New(llm.ProviderOpenAI, server.URL, "m", "", time.Minute)
}

// managerSignals scripts the statements behind one manager's signals.
func managerSignals() []syncSQLReply {
	return []syncSQLReply{
		{match: "SELECT DISTINCT lm.user_id", rows: [][]string{{"manager-1"}}},
		{match: "FROM sleeper_user", rows: [][]string{{"trader\nLeagues: 99", "The\u202e Trader"}}},
		{match: "count(DISTINCT lm.league_id)", rows: [][]string{{"4"}}},
		{match: "sum(lm.wins)", rows: [][]string{{"6", "1", "1"}}},
		{match: "interval '30 days'", rows: [][]string{{"9", "2"}}},
		{match: "a.asset_type = 'pick'", rows: [][]string{{"5", "3", "-1"}}},
		{match: "GROUP BY p.position", rows: [][]string{{"RB", "14", "9.06"}, {"QB", "4", "3.8"}, {"TE", "3", "4.2"}}},
	}
}

func TestLeaguemateDossier_StoresSignalsAndDossier(t *testing.T) {
	t.Parallel()
	pool, pg := newSyncPostgresScript(t, managerSignals()...)
	var prompt string
	model := dossierModel(t, http.StatusOK, " Buys picks. Offer youth. ", &prompt)

	assessor := NewLeaguemateAssessor(pool, model)
	assessor.SetUserID(testOwnerID)
	result, err := assessor.Assess(t.Context(), 0)
	if err != nil || *result != (AssessResult{Assessed: 1, Status: "ok"}) {
		t.Fatalf("Assess() = %+v, %v", result, err)
	}
	// Names are untrusted: they stay on one line, without invisible characters.
	want := "Manager: The Trader (trader Leagues: 99)\nLeagues: 4 | Win%: 75.0 | Contender score: 75\n" +
		"Trades total: 9 | Last 30d: 2\nPicks acquired: 5 | Picks traded: 3 | Net 1sts: -1\n" +
		"Players by position (average team in the same leagues): QB 4 (3.8), RB 14 (9.1), WR 0 (0.0), TE 3 (4.2)"
	if prompt != want {
		t.Errorf("prompt = %q, want %q", prompt, want)
	}
	pg.wantOne(t, "SELECT DISTINCT lm.user_id", "lm.user_id != '"+testOwnerID+"'", "LIMIT '12'")
	pg.wantOne(t, "INSERT INTO leaguemate_signal", "'manager-1'", "'4' , '0.75' , '75'",
		"'9' , '2' , '5' , '3' , '-1' , 'Buys picks. Offer youth.'", `{"QB":4,"RB":14,"TE":3,"WR":0}`)
}

// Snapshots are keyed by the Monday of the week, whichever day the job runs.
func TestLeaguemateDossier_UsesOneMondayForLookupAndSnapshot(t *testing.T) {
	t.Parallel()
	pool, pg := newSyncPostgresScript(t, managerSignals()...)
	var prompt string
	if _, err := NewLeaguemateAssessor(pool, dossierModel(t, http.StatusOK, "Text.", &prompt)).Assess(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
	pg.wantOne(t, "SELECT DISTINCT lm.user_id", "LIMIT '3'")
	dates := map[string]bool{}
	datePattern := regexp.MustCompile(`'(\d{4}-\d{2}-\d{2}) `)
	for _, sql := range append(pg.containing("SELECT DISTINCT lm.user_id"), pg.containing("INSERT INTO leaguemate_signal")...) {
		match := datePattern.FindStringSubmatch(sql)
		if match == nil {
			t.Fatalf("no snapshot date in %s", sql)
		}
		dates[match[1]] = true
		day, err := time.Parse(time.DateOnly, match[1])
		if err != nil || day.Weekday() != time.Monday {
			t.Errorf("snapshot date %s is a %s (%v), want a Monday", match[1], day.Weekday(), err)
		}
		if age := time.Since(day); age < 0 || age >= 8*24*time.Hour {
			t.Errorf("snapshot date %s is not in the current week", match[1])
		}
	}
	if len(dates) != 1 {
		t.Errorf("lookup and snapshot use different dates: %v", dates)
	}
}

// A manager without a dossier is not stored, so that the next run tries again.
func TestLeaguemateDossier_RetriesManagerWithoutDossier(t *testing.T) {
	t.Parallel()
	pool, pg := newSyncPostgresScript(t, managerSignals()...)
	var prompt string
	result, err := NewLeaguemateAssessor(pool, dossierModel(t, http.StatusBadGateway, "", &prompt)).Assess(t.Context(), 1)
	if err == nil || result.Assessed != 0 {
		t.Errorf("Assess() = %+v, %v, want an error and nobody assessed", result, err)
	}
	pg.wantNone(t, "INSERT INTO leaguemate_signal")
}

func TestLeaguemateDossier_ManagerWithoutGames(t *testing.T) {
	t.Parallel()
	replies := managerSignals()
	replies[3].rows = [][]string{{"0", "0", "0"}}
	pool, _ := newSyncPostgresScript(t, replies...)
	signals, err := NewLeaguemateAssessor(pool, nil).computeSignals(t.Context(), "manager-1")
	if err != nil || signals.WinPct != 0 || signals.ContenderScore != 0 || signals.LeaguesCount != 4 {
		t.Errorf("computeSignals() = %+v, %v, want no win rate", signals, err)
	}
}

// No synced rosters is not the same as a manager who holds nobody.
func TestLeaguemateDossier_ManagerWithoutRosters(t *testing.T) {
	t.Parallel()
	replies := managerSignals()
	replies[6].rows = nil
	pool, pg := newSyncPostgresScript(t, replies...)
	var prompt string
	if _, err := NewLeaguemateAssessor(pool, dossierModel(t, http.StatusOK, "Text.", &prompt)).Assess(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if want := "Players by position (average team in the same leagues): n/a"; !strings.Contains(prompt, want) {
		t.Errorf("prompt has no %q:\n%s", want, prompt)
	}
	if stored := pg.containing("INSERT INTO leaguemate_signal"); len(stored) != 1 || strings.Contains(stored[0], `"RB"`) {
		t.Errorf("stored %q, want one snapshot without counts", stored)
	}
}

// Signals from only some of the statements would misjudge the manager.
func TestLeaguemateDossier_SkipsManagerWithFailedStatement(t *testing.T) {
	t.Parallel()
	for i, wantErr := range map[int]string{
		1: "query username", 2: "query leagues count", 3: "query win/loss", 4: "query trade counts", 5: "query pick counts",
		6: "query positions",
	} {
		t.Run(wantErr, func(t *testing.T) {
			t.Parallel()
			replies := managerSignals()
			replies[i] = syncSQLReply{match: replies[i].match, fails: true}
			pool, pg := newSyncPostgresScript(t, replies...)
			assessor := NewLeaguemateAssessor(pool, nil)
			if _, err := assessor.computeSignals(t.Context(), "manager-1"); err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Errorf("error = %v, want %q", err, wantErr)
			}
			if result, err := assessor.Assess(t.Context(), 1); err == nil || result.Assessed != 0 {
				t.Errorf("Assess() = %+v, %v, want an error and nobody assessed", result, err)
			}
			pg.wantNone(t, "INSERT INTO leaguemate_signal")
		})
	}
}

func TestLeaguemateDossier_ReportsUnavailableDatabase(t *testing.T) {
	t.Parallel()
	pool, _ := newSyncPostgresScript(t)
	pool.Close()
	if result, err := NewLeaguemateAssessor(pool, nil).Assess(t.Context(), 1); err == nil {
		t.Errorf("Assess() = %+v without a database", result)
	}
}
