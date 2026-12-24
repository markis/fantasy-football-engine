package config

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ff-engine/internal/models"
)

func loadOwnerYAML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	t.Setenv("LLM_API_KEY", "unused")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

// A config from before these options existed has to keep working unchanged,
// including the options that were removed since.
func TestSleeperOwner_OldConfigKeepsBuiltInOwner(t *testing.T) {
	cfg, err := loadOwnerYAML(t, `
embeddings: {provider: llama-server, dimensions: 768}
sleeper: {seasons: [2026]}
scheduler: {jobs: [{name: a, step: sync.players, mode: full}]}
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sleeper.UserID != models.MarkisUserID {
		t.Errorf("UserID = %q, want the built-in owner", cfg.Sleeper.UserID)
	}
	if got := cfg.Sleeper.LeagueFormats(); !maps.Equal(got, models.LeagueFormats) {
		t.Errorf("LeagueFormats() = %v, want the built-in leagues", got)
	}
}

func TestSleeperOwner_OtherOwnerGetsNoBuiltInLeagues(t *testing.T) {
	cfg, err := loadOwnerYAML(t, "sleeper:\n  userId: \"42\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sleeper.UserID != "42" {
		t.Errorf("UserID = %q, want 42", cfg.Sleeper.UserID)
	}
	if got := cfg.Sleeper.LeagueFormats(); len(got) != 0 {
		t.Errorf("LeagueFormats() = %v, want none: they belong to the built-in owner", got)
	}
}

func TestSleeperOwner_ConfiguredLeagues(t *testing.T) {
	// An unquoted id must keep all of its digits.
	cfg, err := loadOwnerYAML(t, `
sleeper:
  leagues:
    - {id: 1312183009700499456, name: "Superflex", numQbs: 2, market: 2, type: dynasty}
    - {id: "7", name: "Redraft", numQbs: 1, type: redraft}
`)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Sleeper.LeagueFormats()
	if len(got) != 2 {
		t.Fatalf("LeagueFormats() = %v, want only the two configured leagues", got)
	}
	sf := got["1312183009700499456"]
	if sf.Name != "Superflex" || sf.NumQbs != 2 || sf.Market == nil || *sf.Market != 2 || sf.Type != "dynasty" {
		t.Errorf("superflex league = %+v", sf)
	}
	if redraft := got["7"]; redraft.Market != nil || redraft.Type != "redraft" {
		t.Errorf("redraft league = %+v, want no market", redraft)
	}
}

func TestSleeperOwner_EmptyLeagueListMeansNone(t *testing.T) {
	cfg, err := loadOwnerYAML(t, "sleeper:\n  leagues: []\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sleeper.LeagueFormats(); len(got) != 0 {
		t.Errorf("LeagueFormats() = %v, want none", got)
	}
}

func TestSleeperOwner_RejectsUnusableLeagues(t *testing.T) {
	for name, league := range map[string]string{
		"no id":          "{name: x, market: 1}",
		"space in id":    "{id: \" 7\", market: 1}",
		"name as id":     "{id: My dynasty league, market: 1}",
		"same id twice":  "{id: \"7\", market: 1}\n    - {id: 7, market: 2}",
		"unknown market": "{id: \"7\", market: 14}",
		"unknown type":   "{id: \"7\", type: Redraft}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadOwnerYAML(t, "sleeper:\n  leagues:\n    - "+league+"\n")
			if !errors.Is(err, errInvalidLeague) || !strings.Contains(err.Error(), "sleeper.leagues[0]") {
				t.Errorf("Load error = %v, want it to name sleeper.leagues[0]", err)
			}
		})
	}
}

// Following the wrong account stores its leagues as the user's own.
func TestSleeperOwner_RejectsUnusableUserID(t *testing.T) {
	for name, id := range map[string]string{
		"blank":              `""`,
		"username":           "some_name",
		"space after it":     `"42 "`,
		"unexpanded env var": `"${SLEEPER_USER_ID}"`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadOwnerYAML(t, "sleeper:\n  userId: "+id+"\n")
			if !errors.Is(err, errInvalidUserID) || !strings.Contains(err.Error(), "sleeper.userId") {
				t.Errorf("Load error = %v, want it to name sleeper.userId", err)
			}
		})
	}
}

func TestSleeperOwner_NoValueKeepsBuiltInOwner(t *testing.T) {
	for _, body := range []string{"sleeper:\n", "sleeper:\n  userId:\n", "sleeper: {}\n"} {
		cfg, err := loadOwnerYAML(t, body)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Sleeper.UserID != models.MarkisUserID {
			t.Errorf("%q: UserID = %q, want the built-in owner", body, cfg.Sleeper.UserID)
		}
	}
}
