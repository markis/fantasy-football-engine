package sync

import (
	"encoding/json"
	"testing"
	"time"

	"ff-engine/internal/sleeper"
)

// boolAt asserts row[i] is the bool want.
func boolAt(t *testing.T, row []any, i int, want bool) {
	t.Helper()
	if got, ok := row[i].(bool); !ok || got != want {
		t.Fatalf("row[%d]: got %#v, want %v", i, row[i], want)
	}
}

func intPtrAt(t *testing.T, row []any, i, want int) {
	t.Helper()
	if got, ok := row[i].(*int); !ok || got == nil || *got != want {
		t.Fatalf("row[%d]: got %#v, want %d", i, row[i], want)
	}
}

func strPtrAt(t *testing.T, row []any, i int, want string) {
	t.Helper()
	if got, ok := row[i].(*string); !ok || got == nil || *got != want {
		t.Fatalf("row[%d]: got %#v, want %q", i, row[i], want)
	}
}

// nullAt asserts row[i] is null-equivalent: untyped nil or a typed-nil
// pointer (pgx encodes both to SQL NULL).
func nullAt(t *testing.T, row []any, i int) {
	t.Helper()
	switch v := row[i].(type) {
	case nil:
		// untyped nil
	case *string:
		if v != nil {
			t.Fatalf("row[%d]: want null-equivalent, got %q", i, *v)
		}
	default:
		t.Fatalf("row[%d]: unexpected type %T", i, v)
	}
}

// TestProjectPlayerCoercion verifies the ingest pipeline: a decoded
// sleeper.Player with mixed/edge-case field types projects to the exact
// []any the player upsert expects (active -> bool, external IDs -> *string,
// news_updated -> time.Time, depth_chart_position -> *string, empty dates -> nil).
func TestProjectPlayerCoercion(t *testing.T) {
	epoch := float64(1700000000000) // 2023-11-14T22:13:20Z
	wantTS := time.UnixMilli(int64(epoch)).UTC()
	p := &sleeper.Player{
		FirstName:          new("Tom"),
		LastName:           new("Brady"),
		Position:           new("QB"),
		Team:               new("NE"),
		Weight:             new("220"),
		FantasyPositions:   []string{"QB"},
		Age:                new(40),
		Number:             new(12),
		BirthDate:          new("1977-08-03"),
		InjuryStartDate:    new(""), // empty date string must coerce to nil
		DepthChartOrder:    new(1),
		DepthChartPosition: float64(1),                      // int in API; coerced to *string for TEXT column
		Active:             "true",                          // string form, coerced to bool
		EspnID:             new(sleeper.FlexString("8356")), // arrived as a number
		RotoworldID:        new(sleeper.FlexString("8356")),
		NewsUpdated:        epoch,
	}

	row := projectPlayer("3086", p)

	if got, ok := row[0].(string); !ok || got != "3086" {
		t.Fatalf("sleeper_player_id: got %#v", row[0])
	}
	boolAt(t, row, 10, true)           // active string "true" -> bool true
	nullAt(t, row, 14)                 // injury_start_date "" -> nil
	intPtrAt(t, row, 15, 40)           // age *int
	strPtrAt(t, row, 17, "1977-08-03") // birth_date valid date -> *string
	strPtrAt(t, row, 22, "1")          // depth_chart_position float64(1) -> *string("1")
	strPtrAt(t, row, 27, "8356")       // espn_id number -> *string "8356"
	nullAt(t, row, 28)                 // rotowire_id null -> *string(nil) -> SQL NULL
	if got, ok := row[33].(time.Time); !ok || !got.Equal(wantTS) {
		t.Fatalf("news_updated: got %#v, want %v", row[33], wantTS)
	}
}

// TestProjectPlayerDepthChartPositionVariants verifies numeric and string
// depth_chart_position values never pass raw float64/int to pgx.
func TestProjectPlayerDepthChartPositionVariants(t *testing.T) {
	cases := []struct {
		name    string
		in      any
		want    string
		wantNil bool
	}{
		{"float64 int", float64(2), "2", false},
		{"int", 3, "3", false},
		{"json.Number", json.Number("1"), "1", false},
		{"string", "WR", "WR", false},
		{"empty string", "", "", true},
		{"nil", nil, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := projectPlayer("1", &sleeper.Player{DepthChartPosition: tc.in})
			if tc.wantNil {
				nullAt(t, row, 22)
				return
			}
			strPtrAt(t, row, 22, tc.want)
		})
	}
}

// TestProjectPlayerDatesAndNewsUpdated verifies empty date strings coerce to
// nil and unsupported news_updated types coerce to nil instead of raw any.
func TestProjectPlayerDatesAndNewsUpdated(t *testing.T) {
	row := projectPlayer("1", &sleeper.Player{
		BirthDate:       new("  "),
		InjuryStartDate: new(""),
		NewsUpdated:     "not-a-timestamp",
	})
	nullAt(t, row, 14)
	nullAt(t, row, 17)
	nullAt(t, row, 33)

	// Invalid json.Number must also yield nil rather than passing json.Number to pgx.
	row2 := projectPlayer("2", &sleeper.Player{
		NewsUpdated: json.Number("bad"),
	})
	nullAt(t, row2, 33)

	// Valid json.Number converts to UTC time.Time.
	wantTS := time.UnixMilli(1700000000000).UTC()
	row3 := projectPlayer("3", &sleeper.Player{
		NewsUpdated: json.Number("1700000000000"),
	})
	if got, ok := row3[33].(time.Time); !ok || !got.Equal(wantTS) {
		t.Fatalf("news_updated json.Number: got %#v, want %v", row3[33], wantTS)
	}
}

// TestProjectPlayerActiveVariants covers every active-coercion branch.
func TestProjectPlayerActiveVariants(t *testing.T) {
	cases := []struct {
		active any
		want   bool
	}{
		{true, true},
		{false, false},
		{float64(1), true},
		{float64(0), false},
		{"true", true},
		{"True", true},
		{"false", false},
		{nil, false},
	}
	for _, c := range cases {
		row := projectPlayer("1", &sleeper.Player{Active: c.active})
		boolAt(t, row, 10, c.want)
	}
}
