package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestSleeperOwner_RequiresUserIDWhenUnset(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "")
	for _, body := range []string{"", "sleeper:\n", "sleeper:\n  userId:\n", "sleeper: {}\n"} {
		_, err := loadOwnerYAML(t, body)
		if !errors.Is(err, errInvalidUserID) || !strings.Contains(err.Error(), "sleeper.userId") {
			t.Errorf("%q: Load error = %v, want errInvalidUserID naming sleeper.userId", body, err)
		}
	}
}

func TestSleeperOwner_UserIDSourcesAndNoDefaultLeagues(t *testing.T) {
	t.Setenv("TEST_SLEEPER_UID", "77")
	t.Setenv("TEST_SLEEPER_PADDED", " 77 \n")
	t.Setenv("TEST_SLEEPER_UNSET", "")
	cases := []struct {
		name string
		body string
		env  string
		want string
	}{
		{"config literal wins over env", "sleeper:\n  userId: \"42\"\n", "99", "42"},
		{"env fallback when omitted", "sleeper: {}\n", "99", "99"},
		{"env fallback trimmed", "sleeper: {}\n", " 99 \n", "99"},
		{"braced env reference in config", "sleeper:\n  userId: \"${TEST_SLEEPER_UID}\"\n", "99", "77"},
		{"bare env reference in config", "sleeper:\n  userId: \"$TEST_SLEEPER_UID\"\n", "99", "77"},
		{"referenced value trimmed", "sleeper:\n  userId: \"${TEST_SLEEPER_PADDED}\"\n", "99", "77"},
		{"unset reference falls back to SLEEPER_USER_ID", "sleeper:\n  userId: \"${TEST_SLEEPER_UNSET}\"\n", "99", "99"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SLEEPER_USER_ID", tc.env)
			cfg, err := loadOwnerYAML(t, tc.body)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Sleeper.UserID != tc.want {
				t.Errorf("UserID = %q, want %q", cfg.Sleeper.UserID, tc.want)
			}
			if got := cfg.Sleeper.LeagueFormats(); len(got) != 0 {
				t.Errorf("LeagueFormats() = %v, want none when unconfigured", got)
			}
		})
	}
}

func TestSleeperOwner_ConfiguredLeagues(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "")
	// An unquoted id must keep all of its digits.
	cfg, err := loadOwnerYAML(t, `
sleeper:
  userId: "42"
  leagues:
    - {id: 1000000000000000001, name: "Superflex", numQbs: 2, market: 2, type: dynasty}
    - {id: "7", name: "Redraft", numQbs: 1, type: redraft}
`)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Sleeper.LeagueFormats()
	if len(got) != 2 {
		t.Fatalf("LeagueFormats() = %v, want only the two configured leagues", got)
	}
	sf := got["1000000000000000001"]
	if sf.Name != "Superflex" || sf.NumQbs != 2 || sf.Market == nil || *sf.Market != 2 || sf.Type != "dynasty" {
		t.Errorf("superflex league = %+v", sf)
	}
	if redraft := got["7"]; redraft.Market != nil || redraft.Type != "redraft" {
		t.Errorf("redraft league = %+v, want no market", redraft)
	}
}

func TestSleeperOwner_EmptyLeagueListMeansNone(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "")
	cfg, err := loadOwnerYAML(t, "sleeper:\n  userId: \"42\"\n  leagues: []\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sleeper.LeagueFormats(); len(got) != 0 {
		t.Errorf("LeagueFormats() = %v, want none", got)
	}
}

func TestSleeperOwner_RejectsUnusableLeagues(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "")
	for name, league := range map[string]string{
		"no id":          "{name: x, market: 1}",
		"space in id":    "{id: \" 7\", market: 1}",
		"name as id":     "{id: My dynasty league, market: 1}",
		"same id twice":  "{id: \"7\", market: 1}\n    - {id: 7, market: 2}",
		"unknown market": "{id: \"7\", market: 14}",
		"unknown type":   "{id: \"7\", type: Redraft}",
		// The market decides the format of the values, whatever numQbs says.
		"1QB in superflex market": "{id: \"7\", numQbs: 1, market: 2}",
		"superflex in 1QB market": "{id: \"7\", numQbs: 2, market: 1}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadOwnerYAML(t, "sleeper:\n  userId: \"42\"\n  leagues:\n    - "+league+"\n")
			if !errors.Is(err, errInvalidLeague) || !strings.Contains(err.Error(), "sleeper.leagues[0]") {
				t.Errorf("Load error = %v, want it to name sleeper.leagues[0]", err)
			}
		})
	}
}

// Without numQbs the market decides, and three quarterbacks are superflex too.
func TestSleeperOwner_AcceptsNumQbsThatFitsTheMarket(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "42")
	for _, league := range []string{
		"{id: \"7\", market: 1}", "{id: \"7\", market: 2}",
		"{id: \"7\", numQbs: 1, market: 1}", "{id: \"7\", numQbs: 2, market: 2}", "{id: \"7\", numQbs: 3, market: 2}",
	} {
		if _, err := loadOwnerYAML(t, "sleeper:\n  leagues:\n    - "+league+"\n"); err != nil {
			t.Errorf("%s: %v", league, err)
		}
	}
}

// Following the wrong account stores its leagues as the user's own.
func TestSleeperOwner_RejectsUnusableUserID(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "")
	t.Setenv("TEST_SLEEPER_UNSET", "")
	for name, id := range map[string]string{
		"blank":              `""`,
		"username":           "some_name",
		"space after it":     `"42 "`,
		"unexpanded env var": `"${TEST_SLEEPER_UNSET}"`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadOwnerYAML(t, "sleeper:\n  userId: "+id+"\n")
			if !errors.Is(err, errInvalidUserID) || !strings.Contains(err.Error(), "sleeper.userId") {
				t.Errorf("Load error = %v, want it to name sleeper.userId", err)
			}
		})
	}

	t.Setenv("SLEEPER_USER_ID", "not-a-number")
	if _, err := loadOwnerYAML(t, "sleeper: {}\n"); !errors.Is(err, errInvalidUserID) {
		t.Errorf("invalid SLEEPER_USER_ID env: got %v, want errInvalidUserID", err)
	}
}

// SLEEPER_USER_ID must not stand in for text that is no reference, and no digit
// may get lost: either way the daemon would follow another account.
func TestSleeperOwner_RejectsMalformedReference(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "99")
	t.Setenv("TEST_SLEEPER_UID", "77")
	t.Setenv("TEST_SLEEPER_UNSET", "")
	for _, id := range []string{
		"$42", "$$42", "42$", "${42}", "${}", "${TEST_SLEEPER_UID:-5}",
		"${TEST_SLEEPER_UNSET}42", "42${TEST_SLEEPER_UNSET}", "4${TEST_SLEEPER_UNSET}2",
	} {
		t.Run(id, func(t *testing.T) {
			cfg, err := loadOwnerYAML(t, "sleeper:\n  userId: '"+id+"'\n")
			if err == nil {
				t.Fatalf("Load took account %s, want an error", cfg.Sleeper.UserID)
			}
			if !errors.Is(err, errInvalidUserID) || !strings.Contains(err.Error(), id) {
				t.Errorf("Load error = %v, want it to quote the value", err)
			}
		})
	}
}

func TestSleeperOwner_NamesReferenceThatIsBlank(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "")
	t.Setenv("TEST_SLEEPER_UNSET", "")
	_, err := loadOwnerYAML(t, "sleeper:\n  userId: '${TEST_SLEEPER_UNSET}'\n")
	if !errors.Is(err, errInvalidUserID) || !strings.Contains(err.Error(), "${TEST_SLEEPER_UNSET}") {
		t.Errorf("Load error = %v, want it to name the reference", err)
	}
}
