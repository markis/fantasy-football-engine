package query

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"ff-engine/internal/embed"
)

const (
	newsTestID1 = "0b0e9c3c-7f3f-4c57-9d52-6f3f3a2f1a10"
	newsTestID2 = "1c1e9c3c-7f3f-4c57-9d52-6f3f3a2f1a11"
	// The database may answer in any time zone: results are always in UTC.
	newsTestTime    = "2026-12-23 07:30:00-05"
	newsTestTimeUTC = "2026-12-23T12:30:00Z"
)

func storyRows(rows ...[]string) fakeResult {
	return fakeResult{types: []uint32{
		pgtype.UUIDOID, pgtype.TextOID, pgtype.Float8OID, pgtype.TimestamptzOID, pgtype.TimestamptzOID, pgtype.Int8OID,
	}, rows: rows}
}

func recentNewsRows(rows ...[]string) fakeResult {
	return fakeResult{types: []uint32{
		pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TextOID, pgtype.TextOID, pgtype.BoolOID,
	}, rows: rows}
}

func TestSearchNewsResults(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM news_chunk", fakeResult{
		types: []uint32{
			pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TextOID, pgtype.Float8OID, pgtype.TextOID,
		},
		rows: [][]string{
			{newsTestID1, "Allen returns", "https://example.com/1", newsTestTime, "ESPN", "0.75", "He is back."},
			{newsTestID2, "NULL", "NULL", "NULL", "NULL", "0.5", ""},
		},
	}})
	got, err := db.svc.SearchNews(t.Context(), "allen", 5, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// Without a date or a story the keys are absent, not empty.
	assertSameJSON(t, "SearchNews", got, []map[string]any{
		{
			"id": newsTestID1, "title": "Allen returns", "url": "https://example.com/1", "source": "ESPN",
			"similarity": 0.75, "published_at": newsTestTimeUTC, "story": "He is back.",
		},
		{"id": newsTestID2, "title": "", "url": "", "source": "", "similarity": 0.5},
	})
}

func TestSearchNewsFilters(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM news_chunk", fakeResult{}})
	for _, tt := range []struct {
		name           string
		limit          int
		days           *int
		relevantOnly   bool
		want, unwanted []string
	}{
		{"no filter, default limit", 0, nil, false, []string{"'[0.1,0.2]'", "LIMIT '10'"}, []string{"make_interval", "is_relevant"}},
		{"days", 3, new(7), false, []string{"make_interval(days => '7' )", "LIMIT '3'"}, []string{"is_relevant"}},
		{"days never reach into the future", 3, new(-7), false, []string{"make_interval(days => '0' )"}, nil},
		{"relevant only", 3, nil, true, []string{"is_relevant = true", "LIMIT '3'"}, []string{"make_interval"}},
		{"both", 3, new(2), true, []string{"make_interval(days => '2' )", "is_relevant = true", "LIMIT '3'"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := db.svc.SearchNews(t.Context(), "q", tt.limit, tt.days, tt.relevantOnly); err != nil {
				t.Fatal(err)
			}
			db.assertLastStatement(t, tt.want, tt.unwanted)
		})
	}
}

func TestSearchFactsResults(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM fact f", fakeResult{
		types: []uint32{pgtype.UUIDOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.Float8OID, pgtype.Float8OID},
		rows: [][]string{
			{newsTestID1, "Allen is healthy", "high", newsTestTime, "0.75", "0.5"},
			{newsTestID2, "Kelce is out", "NULL", newsTestTime, "0.5", "120.04"},
		},
	}})
	got, err := db.svc.SearchFacts(t.Context(), "injuries", 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "SearchFacts", got, []map[string]any{
		{
			"id": newsTestID1, "fact_text": "Allen is healthy", "confidence": "high",
			"similarity": 0.75, "occurred_at": newsTestTimeUTC, "age_days": 0.5,
		},
		{
			"id": newsTestID2, "fact_text": "Kelce is out", "similarity": 0.5,
			"occurred_at": newsTestTimeUTC, "age_days": 120,
		},
	})
	db.assertLastStatement(t, []string{"LIMIT '10'", "make_interval(days =>", "similarity >="}, nil)
}

// A failed embedding must not read as "nothing found", and must not reach the
// database.
func TestSemanticSearchReportsEmbeddingFailure(t *testing.T) {
	db := newStagedDB(t, "")
	db.svc.embed = embed.New(newStubServer(t, "not JSON"), "test")
	if got, err := db.svc.SearchNews(t.Context(), "q", 5, nil, false); err == nil || !strings.Contains(err.Error(), "embed query") {
		t.Errorf("SearchNews: got %v with error %v, want an embedding error", got, err)
	}
	if got, err := db.svc.SearchFacts(t.Context(), "q", 5, nil, nil); err == nil || !strings.Contains(err.Error(), "embed query") {
		t.Errorf("SearchFacts: got %v with error %v, want an embedding error", got, err)
	}
}

func TestGetStoriesResults(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM story_cluster", storyRows(
		[]string{newsTestID1, "Allen returns", "0.9", newsTestTime, "2026-12-23 13:00:00+00", "4"},
		[]string{newsTestID2, "NULL", "NULL", newsTestTime, newsTestTime, "1"},
	)})
	got, err := db.svc.GetStories(t.Context(), 6, 3)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetStories", got, []map[string]any{
		{
			"id": newsTestID1, "title": "Allen returns", "item_count": 4, "importance_score": 0.9,
			"first_seen_at": newsTestTimeUTC, "last_seen_at": "2026-12-23T13:00:00Z",
		},
		{"id": newsTestID2, "title": "", "item_count": 1, "first_seen_at": newsTestTimeUTC, "last_seen_at": newsTestTimeUTC},
	})
	db.assertLastStatement(t, []string{"make_interval(hours => '6' )", "LIMIT '3'"}, nil)

	if _, err := db.svc.GetStories(t.Context(), 0, -1); err != nil {
		t.Fatal(err)
	}
	db.assertLastStatement(t, []string{"make_interval(hours => '24' )", "LIMIT '5'"}, nil)
}

func TestGetRecentNewsResults(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"FROM news_item ni JOIN source", recentNewsRows(
		[]string{newsTestID1, "Allen returns", "https://example.com/1", newsTestTime, "He is back.", "ESPN", "t"},
		[]string{newsTestID2, "NULL", "NULL", "NULL", "NULL", "NULL", "f"},
	)})
	got, err := db.svc.GetRecentNews(t.Context(), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, "GetRecentNews", got, []map[string]any{
		{
			"id": newsTestID1, "title": "Allen returns", "url": "https://example.com/1", "source": "ESPN",
			"is_relevant": true, "published_at": newsTestTimeUTC, "story": "He is back.",
		},
		{"id": newsTestID2, "title": "", "url": "", "source": "", "is_relevant": false},
	})
	db.assertLastStatement(t, []string{"LIMIT '10'"}, []string{"is_relevant = true"})

	if _, err := db.svc.GetRecentNews(t.Context(), 3, true); err != nil {
		t.Fatal(err)
	}
	db.assertLastStatement(t, []string{"AND ni.is_relevant = true", "LIMIT '3'"}, nil)
}

func TestGetStudyMaterialDigest(t *testing.T) {
	db := newStagedDB(t, "",
		stagedReply{"WHERE COALESCE(ni.published_at, ni.fetched_at) >= now() - make_interval(hours => '48' )", storyRows(
			[]string{newsTestID1, "Allen returns", "0.9", newsTestTime, newsTestTime, "4"},
		)},
		// The digest is for fantasy managers: irrelevant news stays out.
		stagedReply{"make_interval(hours => '48' ) AND ni.is_relevant = true ORDER BY", recentNewsRows(
			[]string{newsTestID1, "Allen practices", "https://example.com/1", newsTestTime, "Full session.", "ESPN", "t"},
			[]string{newsTestID2, "Kelce rests", "https://example.com/2", newsTestTime, "NULL", "NFL", "t"},
		)},
	)
	got, err := db.svc.GetStudyMaterial(t.Context(), 48)
	if err != nil {
		t.Fatal(err)
	}
	const want = `# Self-Study Material

_Generated for the last 48 hours._

## Top Stories

### Allen returns
- Items: 4 | Importance: 0.9

## Recent News

- **Allen practices** (ESPN)
  > Full session.
- **Kelce rests** (NFL)
`
	if got["digest"] != want {
		t.Errorf("digest:\ngot  %q\nwant %q", got["digest"], want)
	}
	stories, _ := got["stories"].([]map[string]any)
	news, _ := got["recent_news"].([]map[string]any)
	if len(stories) != 1 || stories[0]["title"] != "Allen returns" || len(news) != 2 || news[1]["title"] != "Kelce rests" {
		t.Errorf("structured data: got stories %v and news %v", stories, news)
	}
}

func TestGetStudyMaterialDefaultWindowAndFailures(t *testing.T) {
	// Half a digest would look like a quiet day.
	for _, failing := range []string{"FROM story_cluster", "FROM news_item ni JOIN source"} {
		db := newStagedDB(t, "",
			stagedReply{failing, fakeResult{fails: true}},
			stagedReply{"make_interval(hours => '24' )", fakeResult{}},
		)
		if got, err := db.svc.GetStudyMaterial(t.Context(), 0); err == nil {
			t.Errorf("%q failed: got %v, want an error", failing, got)
		}
	}
}
