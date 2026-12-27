package sync

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ff-engine/internal/llm"
)

func TestISOWeekStartTimezone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}

	cases := []struct {
		name string
		now  time.Time
		loc  *time.Location
		want string
	}{
		{
			// Sunday 9:00 PM EDT = Monday 01:00 UTC; in ET this is still Sunday Oct 18,
			// so the ISO week starts Monday Oct 12 (not Oct 19!).
			name: "Sunday 9pm EDT stays in current week",
			now:  time.Date(2026, time.October, 18, 21, 0, 0, 0, ny),
			loc:  ny,
			want: "2026-10-12",
		},
		{
			name: "Sunday 11:59pm EDT stays in current week",
			now:  time.Date(2026, time.October, 18, 23, 59, 0, 0, ny),
			loc:  ny,
			want: "2026-10-12",
		},
		{
			name: "Monday 12:01am EDT starts new week",
			now:  time.Date(2026, time.October, 19, 0, 1, 0, 0, ny),
			loc:  ny,
			want: "2026-10-19",
		},
		{
			// Sunday 9:00 PM EST (standard time, UTC-5) = Monday 02:00 UTC.
			name: "Sunday 9pm EST stays in current week",
			now:  time.Date(2026, time.November, 15, 21, 0, 0, 0, ny),
			loc:  ny,
			want: "2026-11-09",
		},
		{
			name: "Wednesday mid-week returns Monday",
			now:  time.Date(2026, time.October, 14, 15, 30, 0, 0, ny),
			loc:  ny,
			want: "2026-10-12",
		},
		{
			name: "nil location defaults to America/New_York",
			now:  time.Date(2026, time.October, 18, 21, 0, 0, 0, ny),
			loc:  nil,
			want: "2026-10-12",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isoWeekStart(tc.now, tc.loc)
			if got.Format("2006-01-02") != tc.want {
				t.Errorf("isoWeekStart(%v) = %s, want %s", tc.now, got.Format("2006-01-02"), tc.want)
			}
			if got.Hour() != 0 || got.Minute() != 0 || got.Second() != 0 {
				t.Errorf("expected midnight date, got %v", got)
			}
		})
	}
}

func TestBuildDossierPrompt(t *testing.T) {
	sig := &leaguemateSignals{
		DisplayName:    "Alex",
		Username:       "alexff",
		LeaguesCount:   3,
		GamesPlayed:    20,
		WinPct:         0.65,
		ContenderScore: 65,
		TradeCount:     8,
		TradeCount30d:  2,
		PicksAcquired:  5,
		PicksTraded:    1,
		NetFirsts:      2,
	}
	prompt := buildDossierPrompt(sig)

	for _, forbidden := range []string{"overpayer", "value-shopper"} {
		if strings.Contains(strings.ToLower(dossierSystemPrompt+prompt), forbidden) {
			t.Errorf("prompt must not ask LLM to speculate about %q without overpay data", forbidden)
		}
	}
	for _, want := range []string{
		"Alex (alexff)", "Win%: 65.0 | Contender score: 65", "Trades total: 8", "Net 1sts: 2",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if want := "strictly on the user-provided signals"; !strings.Contains(dossierSystemPrompt, want) {
		t.Errorf("system prompt missing %q", want)
	}
}

// Without recorded games the prompt must not show a 0% record, which the LLM
// would read as a team at the bottom of the standings.
func TestBuildDossierPromptWithoutStandings(t *testing.T) {
	prompt := buildDossierPrompt(&leaguemateSignals{DisplayName: "Alex", Username: "alexff", LeaguesCount: 3})
	if want := "Win%: n/a | Contender score: n/a"; !strings.Contains(prompt, want) {
		t.Errorf("prompt missing %q:\n%s", want, prompt)
	}
}

func TestGenerateDossierErrorsAndSuccess(t *testing.T) {
	sig := &leaguemateSignals{DisplayName: "Alex", Username: "alexff"}

	// Nil signals returns errNilSignals.
	a := NewLeaguemateAssessor(nil, nil)
	if _, err := a.generateDossier(t.Context(), nil); !errors.Is(err, errNilSignals) {
		t.Fatalf("nil signals: got %v, want %v", err, errNilSignals)
	}

	// Failing LLM must return an error so Assess skips snapshotting and retries next run.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("llm unavailable"))
	}))
	defer failSrv.Close()
	aFail := NewLeaguemateAssessor(nil, llm.New(llm.ProviderAgentgateway, failSrv.URL, "test", "", 5*time.Second))
	if _, err := aFail.generateDossier(t.Context(), sig); err == nil {
		t.Fatal("expected error on LLM 500 response")
	}

	// Empty LLM text must return an error so Assess does not lock out the manager for the week.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"   "}}]}`))
	}))
	defer emptySrv.Close()
	aEmpty := NewLeaguemateAssessor(nil, llm.New(llm.ProviderAgentgateway, emptySrv.URL, "test", "", 5*time.Second))
	if _, err := aEmpty.generateDossier(t.Context(), sig); err == nil {
		t.Fatal("expected error on empty LLM output")
	}

	// Valid LLM output returns trimmed prose.
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"  Active pick-hoarding rebuilder.  "}}]}`))
	}))
	defer okSrv.Close()
	aOK := NewLeaguemateAssessor(nil, llm.New(llm.ProviderAgentgateway, okSrv.URL, "test", "", 5*time.Second))
	got, err := aOK.generateDossier(t.Context(), sig)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "Active pick-hoarding rebuilder." {
		t.Fatalf("got %q, want trimmed dossier", got)
	}
}
