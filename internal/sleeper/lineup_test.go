package sleeper

import (
	"encoding/json"
	"testing"
)

func TestRosterSlot(t *testing.T) {
	roster := Roster{Players: []string{"1", "2", "3", "4"}, Starters: []string{"1"}, Taxi: []string{"2"}, Reserve: []string{"3"}}
	for id, want := range map[string]string{"1": "starter", "2": "taxi", "3": "reserve", "4": "bench"} {
		if got := roster.Slot(id); got != want {
			t.Errorf("player %s fills %q, want %q", id, got, want)
		}
	}
}

func TestRosterRecord(t *testing.T) {
	for settings, want := range map[string]string{
		`{"wins":9,"losses":5,"ties":0}`: "9-5",
		`{"wins":9,"losses":4,"ties":1}`: "9-4-1",
		`{"wins":0,"losses":0}`:          "0-0",
		`{"waiver_position":3}`:          "",
		`null`:                           "",
	} {
		var roster Roster
		if err := json.Unmarshal([]byte(`{"settings":`+settings+`}`), &roster); err != nil {
			t.Fatal(err)
		}
		if got := roster.Record(); got != want {
			t.Errorf("record of %s = %q, want %q", settings, got, want)
		}
	}
}
