package query

import (
	"strings"
	"testing"
)

func TestRankingColumns(t *testing.T) {
	tests := []struct {
		name           string
		source         string
		superflex      bool
		wantValueCol   string
		wantOverallCol string
		wantPosRankCol string
	}{
		{
			name:           "standard - any source",
			source:         "Dynasty Daddy",
			superflex:      false,
			wantValueCol:   "r.trade_value",
			wantOverallCol: "r.overall_rank",
			wantPosRankCol: "r.position_rank",
		},
		{
			name:           "superflex - Dynasty Daddy uses sf columns",
			source:         "Dynasty Daddy",
			superflex:      true,
			wantValueCol:   "r.sf_trade_value",
			wantOverallCol: "r.sf_overall_rank",
			wantPosRankCol: "r.sf_position_rank",
		},
		{
			name:           "superflex - KeepTradeCut uses sf columns",
			source:         "KeepTradeCut",
			superflex:      true,
			wantValueCol:   "r.sf_trade_value",
			wantOverallCol: "r.sf_overall_rank",
			wantPosRankCol: "r.sf_position_rank",
		},
		{
			name:           "superflex - FantasyCalc keeps trade_value, COALESCE ranks",
			source:         srcFantasyCalc,
			superflex:      true,
			wantValueCol:   "r.trade_value",
			wantOverallCol: "COALESCE(r.sf_overall_rank, r.overall_rank)",
			wantPosRankCol: "COALESCE(r.sf_position_rank, r.position_rank)",
		},
		{
			name:           "standard - FantasyCalc",
			source:         srcFantasyCalc,
			superflex:      false,
			wantValueCol:   "r.trade_value",
			wantOverallCol: "r.overall_rank",
			wantPosRankCol: "r.position_rank",
		},
		{
			name:           "standard - FantasyPros ECR",
			source:         srcFantasyPros,
			superflex:      false,
			wantValueCol:   "r.trade_value",
			wantOverallCol: "r.overall_rank",
			wantPosRankCol: "r.position_rank",
		},
		{
			name:           "superflex - FantasyPros ECR falls back to standard ranks",
			source:         srcFantasyPros,
			superflex:      true,
			wantValueCol:   "r.trade_value",
			wantOverallCol: "COALESCE(r.sf_overall_rank, r.overall_rank)",
			wantPosRankCol: "COALESCE(r.sf_position_rank, r.position_rank)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotValue, gotOverall, gotPosRank := rankingColumns(tt.source, tt.superflex)
			if gotValue != tt.wantValueCol {
				t.Errorf("valueCol = %q, want %q", gotValue, tt.wantValueCol)
			}
			if gotOverall != tt.wantOverallCol {
				t.Errorf("overallCol = %q, want %q", gotOverall, tt.wantOverallCol)
			}
			if gotPosRank != tt.wantPosRankCol {
				t.Errorf("posRankCol = %q, want %q", gotPosRank, tt.wantPosRankCol)
			}
		})
	}
}

func TestBuildRankingsQuery(t *testing.T) {
	wr := "WR"
	tests := []struct {
		name        string
		position    *string
		limit       int
		source      string
		market      int
		superflex   bool
		wantOrderBy string
		wantParams  int
	}{
		{
			name:        "FantasyPros ECR overall orders by overall_rank ASC",
			position:    nil,
			limit:       20,
			source:      srcFantasyPros,
			market:      1,
			superflex:   false,
			wantOrderBy: "ORDER BY r.overall_rank ASC NULLS LAST, p.sleeper_player_id LIMIT $3 OFFSET $4",
			wantParams:  4,
		},
		{
			name:        "FantasyPros ECR by position orders by position_rank ASC",
			position:    &wr,
			limit:       10,
			source:      srcFantasyPros,
			market:      1,
			superflex:   false,
			wantOrderBy: "ORDER BY r.position_rank ASC NULLS LAST, p.sleeper_player_id LIMIT $4 OFFSET $5",
			wantParams:  5,
		},
		{
			name:        "FantasyPros ECR superflex orders by COALESCE overall_rank ASC",
			position:    nil,
			limit:       15,
			source:      srcFantasyPros,
			market:      1,
			superflex:   true,
			wantOrderBy: "ORDER BY COALESCE(r.sf_overall_rank, r.overall_rank) ASC NULLS LAST, p.sleeper_player_id LIMIT $3 OFFSET $4",
			wantParams:  4,
		},
		{
			name:        "FantasyPros ECR superflex by position orders by COALESCE position_rank ASC",
			position:    &wr,
			limit:       15,
			source:      srcFantasyPros,
			market:      1,
			superflex:   true,
			wantOrderBy: "ORDER BY COALESCE(r.sf_position_rank, r.position_rank) ASC NULLS LAST, p.sleeper_player_id LIMIT $4 OFFSET $5",
			wantParams:  5,
		},
		{
			name:        "Dynasty Daddy standard orders by trade_value DESC",
			position:    nil,
			limit:       15,
			source:      srcDynastyDaddy,
			market:      14,
			superflex:   false,
			wantOrderBy: "ORDER BY r.trade_value DESC NULLS LAST, p.sleeper_player_id LIMIT $3 OFFSET $4",
			wantParams:  4,
		},
		{
			name:        "Dynasty Daddy superflex orders by sf_trade_value DESC",
			position:    &wr,
			limit:       25,
			source:      srcDynastyDaddy,
			market:      14,
			superflex:   true,
			wantOrderBy: "ORDER BY r.sf_trade_value DESC NULLS LAST, p.sleeper_player_id LIMIT $4 OFFSET $5",
			wantParams:  5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sql, params := buildRankingsQuery(tt.position, tt.limit, 0, tt.source, tt.market, tt.superflex)
			if !strings.Contains(sql, tt.wantOrderBy) {
				t.Errorf("SQL missing %q:\n%s", tt.wantOrderBy, sql)
			}
			if tt.position != nil && !strings.Contains(sql, "AND p.position = $3") {
				t.Errorf("SQL does not filter by position:\n%s", sql)
			}
			if len(params) != tt.wantParams {
				t.Errorf("len(params) = %d, want %d (%v)", len(params), tt.wantParams, params)
			}
			if params[len(params)-1] != 0 || params[len(params)-2] != tt.limit {
				t.Errorf("last params (limit, offset) = %v, %v, want %d, 0",
					params[len(params)-2], params[len(params)-1], tt.limit)
			}
		})
	}
}

// TestRankingColumnsFantasyCalcSuperflexHasSfData verifies that the
// FantasyCalc superflex path uses COALESCE so rows with sf_overall_rank
// get the sf value while rows without it fall back to overall_rank.
// This is a structural assertion on the SQL expression, not a DB test.
func TestRankingColumnsFantasyCalcSuperflexHasSfData(t *testing.T) {
	_, overallCol, _ := rankingColumns(srcFantasyCalc, true)
	if !strings.Contains(overallCol, "COALESCE") {
		t.Fatalf("FantasyCalc superflex overallCol should use COALESCE, got %q", overallCol)
	}
	if !strings.Contains(overallCol, "sf_overall_rank") {
		t.Fatalf("FantasyCalc superflex overallCol should reference sf_overall_rank, got %q", overallCol)
	}
	if !strings.Contains(overallCol, "overall_rank") {
		t.Fatalf("FantasyCalc superflex overallCol should fall back to overall_rank, got %q", overallCol)
	}
}
