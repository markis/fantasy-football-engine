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
	got, err := db.svc.SearchNews(t.Context(), "allen", 5, 0, false)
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
		relevantOnly   bool
		want, unwanted []string
	}{
		{"default limit", 0, false, []string{"'[0.1,0.2]'", "LIMIT '10'"}, []string{"is_relevant"}},
		{"relevant only", 3, true, []string{"is_relevant = true", "LIMIT '3'"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := db.svc.SearchNews(t.Context(), "q", tt.limit, 7, tt.relevantOnly); err != nil {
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
	if got, err := db.svc.SearchNews(t.Context(), "q", 5, 0, false); err == nil || !strings.Contains(err.Error(), "embed query") {
		t.Errorf("SearchNews: got %v with error %v, want an embedding error", got, err)
	}
	if got, err := db.svc.SearchFacts(t.Context(), "q", 5, nil, nil); err == nil || !strings.Contains(err.Error(), "embed query") {
		t.Errorf("SearchFacts: got %v with error %v, want an embedding error", got, err)
	}
}

func TestGetStoriesResults(t *testing.T) {
	db := newStagedDB(t, "", stagedReply{"AS importance", storyRows(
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

// studyNewsRows are articles for the study material: id, story, title, link, source,
// time, summary and the text of the feed.
func studyNewsRows(rows ...[]string) fakeResult {
	return fakeResult{types: []uint32{
		pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TextOID, pgtype.TimestamptzOID, pgtype.TextOID, pgtype.TextOID,
	}, rows: rows}
}

// Without a user the digest has the form that it had before there were tiers.
func TestGetStudyMaterialDigest(t *testing.T) {
	db := newStagedDB(t, "",
		stagedReply{"make_interval(hours => '48' ) AS recent", storyRows(
			[]string{newsTestID1, "Allen returns", "0.9", newsTestTime, newsTestTime, "4"},
		)},
		stagedReply{"make_interval(hours => '48' ) ORDER BY", studyNewsRows(
			[]string{newsTestID1, "", "Allen practices", "https://example.com/1", "ESPN", newsTestTime, "Full session.", "Not this."},
			[]string{newsTestID2, "", "Kelce rests", "https://example.com/2", "NFL", newsTestTime, "", ""},
		)},
		stagedReply{"FROM player p", fakeResult{}},
		stagedReply{"FROM fact", fakeResult{}},
	)
	got, err := db.svc.GetStudyMaterial(t.Context(), &StudyOptions{Hours: 48, MaxStories: -1, MaxNews: -1})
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
	assertSameJSON(t, "stories", stories, []map[string]any{{
		"id": newsTestID1, "title": "Allen returns", "importance_score": 0.9, "item_count": 4,
		"first_seen_at": newsTestTimeUTC, "last_seen_at": newsTestTimeUTC,
		"player_ids": []string{}, "player_names": []string{}, "signals": []string{},
	}})
	assertSameJSON(t, "recent_news", news[:1], []map[string]any{{ // the digest has the text
		"id": newsTestID1, "title": "Allen practices", "url": "https://example.com/1", "source": "ESPN", "is_relevant": true,
		"published_at": newsTestTimeUTC, "player_ids": []string{}, "player_names": []string{}, "signals": []string{},
	}})
}

func TestGetStudyMaterialDefaultWindowAndFailures(t *testing.T) {
	// Half a digest would look like a quiet day.
	for _, failing := range []string{"AS importance", "FROM news_item ni JOIN source", "FROM player p", "FROM fact"} {
		db := newStagedDB(t, "",
			stagedReply{failing, fakeResult{fails: true}},
			stagedReply{"make_interval(hours => '24' )", fakeResult{}},
			stagedReply{"FROM player p", fakeResult{}},
			stagedReply{"FROM fact", fakeResult{}},
		)
		if got, err := db.svc.GetStudyMaterial(t.Context(), &StudyOptions{}); err == nil {
			t.Errorf("%q failed: got %v, want an error", failing, got)
		}
	}
}
