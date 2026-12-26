package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mmcdole/gofeed"
	"github.com/pgvector/pgvector-go"

	"ff-engine/internal/embed"
	"ff-engine/internal/llm"
	"ff-engine/internal/models"
)

// --- simhash ---

// Fingerprints are stored and compared with new ones, so they must not change.
func TestSimhashCompute_StableFingerprint(t *testing.T) {
	const html = "<p>Josh Allen&nbsp;(knee)\u00a0is <b>OUT</b>\n for  Week 5.</p>"
	if got := SimhashCompute(html); got != -4536811874811147088 {
		t.Errorf("SimhashCompute() = %d, want the fingerprint stored so far", got)
	}
}

func TestSimhashCompute(t *testing.T) {
	if got := SimhashCompute(""); got != 0 {
		t.Fatalf("empty text must hash to 0, got %d", got)
	}
	a := SimhashCompute("the quick brown fox jumps over the lazy dog")
	b := SimhashCompute("the quick brown fox jumps over the lazy dog")
	if a != b {
		t.Fatal("identical text must produce identical fingerprints")
	}
	// Small edit -> small Hamming distance; unrelated text -> larger.
	closeText := SimhashCompute("the quick brown fox jumps over the lazy dogs")
	if HammingDistance(a, closeText) > 10 {
		t.Fatalf("near-duplicate distance too large: %d", HammingDistance(a, closeText))
	}
	farText := SimhashCompute("completely unrelated words about tax policy and quilting")
	if HammingDistance(a, farText) < 10 {
		t.Fatalf("unrelated distance suspiciously small: %d", HammingDistance(a, farText))
	}
}

func TestHammingDistance(t *testing.T) {
	if got := HammingDistance(0, 0); got != 0 {
		t.Fatalf("equal values: %d", got)
	}
	if got := HammingDistance(0, 7); got != 3 {
		t.Fatalf("0 vs 7: %d", got)
	}
	if got := HammingDistance(-1, 0); got != 64 {
		t.Fatalf("all bits set: %d", got)
	}
}

func TestTokenize(t *testing.T) {
	if got := tokenize(""); got != nil {
		t.Fatalf("empty: %v", got)
	}
	got := tokenize("  Hello   <b>World</b> ")
	if len(got) != 2 || got[0] != "hello" || got[1] != "world" {
		t.Fatalf("tokenize wrong: %v", got)
	}
}

// --- URL / content hashing ---

func TestCanonicalizeURL(t *testing.T) {
	cases := map[string]string{
		"https://Example.com/path/":        "https://example.com/path",
		"http://example.com":               "http://example.com/",
		"https://example.com/a?b=1":        "https://example.com/a?b=1",
		"":                                 "",
		"://bad-url":                       "://bad-url", // unparseable passes through
		"//example.com/x":                  "https://example.com/x",
		"https://example.com/deep/path///": "https://example.com/deep/path",
	}
	for in, want := range cases {
		if got := canonicalizeURL(in); got != want {
			t.Errorf("canonicalizeURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestURLAndContentHash(t *testing.T) {
	// Equivalent URLs hash identically after canonicalization.
	if urlHash("https://a.com/x/") != urlHash("https://a.com/x") {
		t.Fatal("equivalent URLs must hash the same")
	}
	if urlHash("https://a.com/x") == urlHash("https://a.com/y") {
		t.Fatal("distinct URLs must hash differently")
	}
	if got := contentHash(""); got != "" {
		t.Fatalf("empty content hash: %q", got)
	}
	if len(contentHash("text")) != 64 {
		t.Fatalf("content hash must be sha256 hex: %q", contentHash("text"))
	}
}

// --- feed item normalization ---

func feedItem(link, title, content, description string, published *time.Time) *gofeed.Item {
	return &gofeed.Item{Link: link, Title: title, Content: content, Description: description, PublishedParsed: published}
}

func TestExtractAuthor(t *testing.T) {
	if got := extractAuthor(&gofeed.Item{}); got != "" {
		t.Fatalf("no author: %q", got)
	}
	if got := extractAuthor(&gofeed.Item{Author: &gofeed.Person{Name: "Pat"}}); got != "Pat" {
		t.Fatalf("author: %q", got)
	}
	item := &gofeed.Item{Authors: []*gofeed.Person{{Name: "Sam"}}}
	if got := extractAuthor(item); got != "Sam" {
		t.Fatalf("authors fallback: %q", got)
	}
}

func TestExtractContentFields(t *testing.T) {
	html, summary, text := extractContentFields(feedItem("", "t", "<p>Bold <b>move</b></p>", "short desc", nil))
	if html != "<p>Bold <b>move</b></p>" || summary != "short desc" || text != "Bold move" {
		t.Fatalf("content fields wrong: %q %q %q", html, summary, text)
	}
	// No content: description serves as both, summary stays raw.
	html, summary, text = extractContentFields(feedItem("", "t", "", "plain summary", nil))
	if html != "plain summary" || summary != "plain summary" || text != "plain summary" {
		t.Fatalf("description fallback wrong: %q %q %q", html, summary, text)
	}
	// Long content without description: summary derives from stripped content, capped.
	long := "<p>" + repeatChar('x', 600) + "</p>"
	_, summary, _ = extractContentFields(feedItem("", "t", long, "", nil))
	if len(summary) != 500 {
		t.Fatalf("derived summary must cap at 500, got %d", len(summary))
	}
}

func repeatChar(c byte, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = c
	}
	return string(b)
}

func TestResolvePublished(t *testing.T) {
	if got := resolvePublished(&gofeed.Item{}); got != nil {
		t.Fatalf("no timestamps: %v", got)
	}
	pub := time.Date(2026, 8, 1, 12, 0, 0, 0, time.FixedZone("X", 3600))
	got := resolvePublished(&gofeed.Item{PublishedParsed: &pub})
	if got == nil || got.UTC().Hour() != 11 {
		t.Fatalf("published must win and be UTC: %v", got)
	}
	upd := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	got = resolvePublished(&gofeed.Item{UpdatedParsed: &upd})
	if got == nil || !got.Equal(upd) {
		t.Fatalf("updated fallback: %v", got)
	}
}

func TestNormalizeFeedItem(t *testing.T) {
	pub := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	item := feedItem("https://example.com/story/", "Big Story", "<p>Some article body text here.</p>", "Some article body text here.", &pub)
	item.GUID = "guid-1"
	n := normalizeFeedItem(item)
	if n.guid != "guid-1" || n.title != "Big Story" {
		t.Fatalf("identity fields wrong: %+v", n)
	}
	if n.cURL != "https://example.com/story" || n.cURLHash == "" || n.cHash == "" {
		t.Fatalf("derived fields wrong: %+v", n)
	}
	if n.published == nil || !n.published.Equal(pub) {
		t.Fatalf("published wrong: %v", n.published)
	}
	if n.bodyStatus != "pending" {
		t.Fatalf("short body with link must be pending: %q", n.bodyStatus)
	}
	// GUID falls back to link; long content marks fetched.
	long := repeatChar('y', 2500)
	n = normalizeFeedItem(feedItem("https://example.com/x", "T", long, "", nil))
	if n.guid != "https://example.com/x" {
		t.Fatalf("guid fallback: %q", n.guid)
	}
	if n.bodyStatus != statusFetched {
		t.Fatalf("long content must be fetched: %q", n.bodyStatus)
	}
	if n.simhash == 0 {
		t.Fatal("simhash must be computed from content")
	}
}

// An item whose feed gives no date is dated from the fetch: a NULL published_at
// would hide it from every recency filter.
func TestInsertPublished(t *testing.T) {
	pub := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if got, inferred := insertPublished(&normalizedItem{published: &pub}); inferred || got == nil || !got.Equal(pub) {
		t.Errorf("got %v, inferred %v, want the feed's date", got, inferred)
	}
	before := time.Now().UTC()
	got, inferred := insertPublished(&normalizedItem{})
	after := time.Now().UTC()
	if !inferred || got == nil || got.Before(before) || got.After(after) {
		t.Errorf("got %v, inferred %v, want the fetch time", got, inferred)
	}
	if !normalizeFeedItem(feedItem("https://example.com/x", "T", "text", "", nil)).publishedInferred {
		t.Error("an undated entry must be marked as dated from the fetch")
	}
}

// The chunker re-chunks an item when content_hash changes, so the hash must
// follow the article text even when the feed's description stays the same.
func TestNormalizeFeedItem_ContentHashFollowsText(t *testing.T) {
	const desc = "Barkley is dealing with a knee issue."
	before := normalizeFeedItem(feedItem("https://example.com/x", "T", "<p>Barkley is questionable.</p>", desc, nil))
	after := normalizeFeedItem(feedItem("https://example.com/x", "T", "<p>Barkley is questionable. UPDATE: he is out.</p>", desc, nil))
	if before.cHash == after.cHash {
		t.Fatal("content hash must change with the article text")
	}
	if before.cHash != contentHash(before.contentText) {
		t.Fatal("content hash must be the hash of the stored text")
	}
	imageOnly := normalizeFeedItem(feedItem("https://example.com/x", "T", `<img src="a.png">`, "", nil))
	if imageOnly.cHash == "" {
		t.Fatal("an item without text must still get a content hash")
	}
}

func TestIsEvergreen(t *testing.T) {
	f := NewRSSFetcher(nil, []string{"evergreen.example.com"})
	if !f.isEvergreen("https://evergreen.example.com/post/1") {
		t.Fatal("matching pattern must be evergreen")
	}
	if f.isEvergreen("https://news.example.com/post/1") {
		t.Fatal("non-matching pattern must not be evergreen")
	}
	if f.isEvergreen("") {
		t.Fatal("empty URL must not be evergreen")
	}
}

// --- enrich helpers ---

func TestExtractEntities(t *testing.T) {
	ents := extractEntities("The Philadelphia Eagles signed Saquon Barkley to a big contract.", "Eagles news")
	set := map[string]bool{}
	for _, e := range ents {
		set[e] = true
	}
	if !set["Philadelphia Eagles"] {
		t.Fatalf("team by city must resolve: %v", ents)
	}
	if !set["Saquon Barkley"] {
		t.Fatalf("capitalized name must resolve: %v", ents)
	}
	// Abbreviation form also maps to the full team name.
	ents = extractEntities("KC looks strong this season.", "")
	if !slices.Contains(ents, "Kansas City Chiefs") {
		t.Fatalf("abbr must resolve: %v", ents)
	}
}

func TestExtractEntitiesPrecompiledRegexParity(t *testing.T) {
	if len(teamRegexes) != len(models.NFLTeams) {
		t.Fatalf("teamRegexes len = %d, want %d", len(teamRegexes), len(models.NFLTeams))
	}
	if len(posRegexes) != len(fantasyPositions) {
		t.Fatalf("posRegexes len = %d, want %d", len(posRegexes), len(fantasyPositions))
	}

	cases := []struct {
		name     string
		text     string
		title    string
		want     []string
		unwanted []string
	}{
		{
			name: "nickname only",
			text: "The 49ers clinched the division.",
			want: []string{"San Francisco 49ers"},
		},
		{
			name: "multi-word city only",
			text: "Rain expected in Green Bay on Sunday.",
			want: []string{"Green Bay Packers"},
		},
		{
			name: "abbreviation and positions",
			text: "SF promoted a rookie WR and starting TE while QB rested.",
			want: []string{"San Francisco 49ers", "WR", "TE", "QB"},
		},
		{
			name:     "word boundary prevents substring false positives",
			text:     "WRite up on a Kicker in SF99 with RB1 status.",
			unwanted: []string{"WR", "K", "RB", "San Francisco 49ers"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ents := extractEntities(tc.text, tc.title)
			for _, w := range tc.want {
				if !slices.Contains(ents, w) {
					t.Errorf("missing expected entity %q in %v", w, ents)
				}
			}
			for _, u := range tc.unwanted {
				if slices.Contains(ents, u) {
					t.Errorf("unexpected entity %q matched in %v", u, ents)
				}
			}
		})
	}
}

func TestNearDupQueryBoundedByTimeWindow(t *testing.T) {
	if timeWindowHours != 48 {
		t.Fatalf("timeWindowHours = %d, want 48", timeWindowHours)
	}
	if !strings.Contains(nearDupQuery, "created_at >= $3::timestamptz - make_interval(hours => $4)\n") {
		t.Fatalf("nearDupQuery must not look back further than $4 hours, got:\n%s", nearDupQuery)
	}
	if !strings.Contains(nearDupQuery, "created_at < $3\n") {
		t.Fatalf("nearDupQuery must restrict to prior items created_at < $3, got:\n%s", nearDupQuery)
	}
}

func TestNewEmbedderDefaultsBatchSize(t *testing.T) {
	e := NewEmbedder(nil, nil, 0, 0)
	if e.batchSize != defaultEmbedBatchSize {
		t.Fatalf("default batchSize = %d, want %d", e.batchSize, defaultEmbedBatchSize)
	}
	if e.maxConcurrency != 8 {
		t.Fatalf("default maxConcurrency = %d, want 8", e.maxConcurrency)
	}

	e2 := NewEmbedder(nil, nil, 16, 4)
	if e2.batchSize != 16 || e2.maxConcurrency != 4 {
		t.Fatalf("explicit settings = (%d, %d), want (16, 4)", e2.batchSize, e2.maxConcurrency)
	}
}

// newEmbedStub is an embedding server that rejects any request containing the
// text "bad". Otherwise it answers each text, which must be a number, with a
// one-element vector holding that number.
func newEmbedStub(t *testing.T) (*embed.Client, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if slices.Contains(req.Input, "bad") {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"input is too large to process. increase the physical batch size"}}`)
			return
		}
		vectors := make([]string, len(req.Input))
		for i, text := range req.Input {
			vectors[i] = `{"embedding":[` + text + `]}`
		}
		_, _ = io.WriteString(w, `{"data":[`+strings.Join(vectors, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return embed.New(srv.URL, "test-model"), &requests
}

func numberedChunks(n int) []chunkItem {
	items := make([]chunkItem, n)
	for i := range items {
		items[i] = chunkItem{id: uuid.New(), text: strconv.Itoa(i)}
	}
	return items
}

// checkStoredVectors asserts that every chunk is stored with its own vector. The
// embedding stub returns the number in a chunk's text as its vector.
func checkStoredVectors(t *testing.T, chunks []chunkItem, vecs [][]float32) {
	t.Helper()
	for i, q := range queueEmbeddings(chunks, vecs).QueuedQueries {
		vec, ok := q.Arguments[0].(pgvector.Vector)
		if !ok || strconv.Itoa(int(vec.Slice()[0])) != chunks[i].text || q.Arguments[1] != chunks[i].id {
			t.Errorf("chunk %s (%s) is stored with the arguments %v", chunks[i].text, chunks[i].id, q.Arguments)
		}
	}
}

func TestEmbedSliceSendsHealthyChunksInOneRequest(t *testing.T) {
	client, requests := newEmbedStub(t)
	items := numberedChunks(32)

	embedded, vecs, _ := NewEmbedder(nil, client, 32, 8).embedSlice(context.Background(), items)
	if !slices.Equal(embedded, items) || len(vecs) != len(items) {
		t.Fatalf("embedded %d chunks with %d vectors, want all %d", len(embedded), len(vecs), len(items))
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("sent %d requests, want 1", got)
	}
	checkStoredVectors(t, embedded, vecs)
}

func TestEmbedSliceBadChunkOnlyLosesItself(t *testing.T) {
	client, _ := newEmbedStub(t)
	items := numberedChunks(32)
	items[7].text = "bad"

	embedded, vecs, _ := NewEmbedder(nil, client, 32, 8).embedSlice(context.Background(), items)
	if want := slices.Delete(slices.Clone(items), 7, 8); !slices.Equal(embedded, want) {
		t.Fatalf("embedded %d chunks, want every chunk except the bad one (%d)", len(embedded), len(want))
	}
	checkStoredVectors(t, embedded, vecs)
}

// Each request in an outage takes the time of its retries, so the slice does not
// try every chunk. A single failure can be the fault of the chunk.
func TestEmbedSliceEndsInAnOutage(t *testing.T) {
	const chunks = 5
	for name, tc := range map[string]struct {
		unavailable                func(request, inputs int) bool
		wantRequests, wantEmbedded int
	}{
		"outage":                    {func(int, int) bool { return true }, 2, 0},
		"only the batch is refused": {func(_, inputs int) bool { return inputs > 1 }, 1 + chunks, chunks},
		"one chunk is refused":      {func(request, _ int) bool { return request == 1 || request == 3 }, 1 + chunks, chunks - 1},
	} {
		t.Run(name, func(t *testing.T) {
			requests := 0
			client := newScriptedEmbedder(t, func(inputs int) int {
				requests++
				if tc.unavailable(requests, inputs) {
					return -1
				}
				return inputs
			})
			embedded, vecs, err := NewEmbedder(nil, client, chunks, 1).embedSlice(t.Context(), numberedChunks(chunks))
			if requests != tc.wantRequests || len(embedded) != tc.wantEmbedded || len(vecs) != tc.wantEmbedded {
				t.Errorf("%d requests, %d chunks and %d vectors, want %d requests and %d chunks",
					requests, len(embedded), len(vecs), tc.wantRequests, tc.wantEmbedded)
			}
			if complete := tc.wantEmbedded == chunks; complete != (err == nil) {
				t.Errorf("error = %v with %d of %d chunks embedded", err, len(embedded), chunks)
			}
		})
	}
}

func TestExtractTopics(t *testing.T) {
	topics := extractTopics("He is questionable with a hamstring injury.", "depth chart notes")
	set := map[string]bool{}
	for _, tp := range topics {
		set[tp] = true
	}
	if !set["injury"] || !set["depth chart"] {
		t.Fatalf("topics wrong: %v", topics)
	}
	if len(extractTopics("nothing relevant here", "plain words")) != 0 {
		t.Fatal("no keywords must yield no topics")
	}
}

func TestComputeQuality(t *testing.T) {
	cases := []struct {
		n    int
		want float64
	}{
		{6000, 0.9},
		{2000, 0.75},
		{500, 0.5},
		{100, 0.3},
		{10, 0.1},
	}
	for _, tc := range cases {
		text := repeatChar('z', tc.n)
		if got := computeQuality(text, ""); got != tc.want {
			t.Errorf("len %d: got %v, want %v", tc.n, got, tc.want)
		}
	}
	// Empty content falls back to summary length.
	if got := computeQuality("", repeatChar('z', 300)); got != 0.5 {
		t.Fatalf("summary fallback: %v", got)
	}
}

// --- facts helpers ---

func TestParseFactsJSON(t *testing.T) {
	raw := `Here are the facts: [{"fact":"Saquon Barkley was limited in practice.","confidence":"high",` +
		`"occurredAt":null,"entities":["Saquon Barkley"],"topics":["injury"]},{"fact":"","confidence":"low"}] trailing prose`
	facts, err := parseFactsJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 {
		t.Fatalf("empty fact strings must be dropped: %d", len(facts))
	}
	if facts[0].Fact == "" || facts[0].Confidence != "high" {
		t.Fatalf("fact wrong: %+v", facts[0])
	}
}

// An answer that means "no facts" retires the item, so it must not be mixed up
// with an answer that could not be read.
func TestParseFactsJSON_NoFactsVersusUnreadable(t *testing.T) {
	for _, answer := range []string{"[]", "```json\n[]\n```", "There are no fantasy-relevant facts here."} {
		if facts, err := parseFactsJSON(answer); err != nil || len(facts) != 0 {
			t.Errorf("answer %q: facts = %v, err = %v, want none and no error", answer, facts, err)
		}
	}
	for name, answer := range map[string]string{
		"cut off in first fact":  `[{"fact":"Saquon Barkley was limi`,
		"cut off in second fact": `[{"fact":"A","entities":[],"topics":[]},{"fact":"B`,
		"entities as string":     `[{"fact":"A","entities":"Saquon Barkley"}]`,
		"single object":          `{"fact":"not an array"}`,
		"trailing comma":         `[{"fact":"A"},]`,
	} {
		if facts, err := parseFactsJSON(answer); !errors.Is(err, errMalformedFacts) || facts != nil {
			t.Errorf("%s: facts = %v, err = %v, want errMalformedFacts", name, facts, err)
		}
	}
}

func TestFactSource_RetryExpired(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	fresh, old := now.Add(-time.Hour), now.Add(-factsRetryWindow-time.Minute)
	if (&factSource{createdAt: &fresh}).retryExpired(now) {
		t.Error("a fresh item must be retried")
	}
	if !(&factSource{createdAt: &old}).retryExpired(now) {
		t.Error("an old item must be given up, or it holds a batch slot forever")
	}
	if !(&factSource{}).retryExpired(now) {
		t.Error("an item of unknown age must not be retried forever")
	}
}

func TestFilterValidFacts(t *testing.T) {
	short := "too short"
	ok := "This fact is definitely long enough to count."
	facts := make([]llmFact, maxFactsPerItem+5)
	for i := range facts {
		facts[i] = llmFact{Fact: ok, Confidence: "high"}
	}
	facts[0] = llmFact{Fact: "  " + short + "  "}
	valid := filterValidFacts(facts)
	if len(valid) != maxFactsPerItem {
		t.Fatalf("cap must be %d, got %d", maxFactsPerItem, len(valid))
	}
	if valid[0].text != ok {
		t.Fatalf("valid fact text wrong: %q", valid[0].text)
	}
}

func TestResolveOccurredAt(t *testing.T) {
	pub := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	created := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	if got := resolveOccurredAt(&llmFact{}, &pub, &created); !got.Equal(pub) {
		t.Fatalf("published must win: %v", got)
	}
	if got := resolveOccurredAt(&llmFact{}, nil, &created); !got.Equal(created) {
		t.Fatalf("created must be second: %v", got)
	}
	llmAt := "2026-07-15T10:00:00Z"
	if got := resolveOccurredAt(&llmFact{OccurredAt: &llmAt}, nil, nil); got.Format(time.RFC3339) != llmAt {
		t.Fatalf("llm value must be third: %v", got)
	}
	bad := "not-a-time"
	if got := resolveOccurredAt(&llmFact{OccurredAt: &bad}, nil, nil); got.IsZero() {
		t.Fatal("bad llm value must fall back to now")
	}
	if got := resolveOccurredAt(&llmFact{}, nil, nil); got.IsZero() {
		t.Fatal("no values must fall back to now")
	}
}

func TestNormalizeConfidence(t *testing.T) {
	for _, ok := range []string{"high", "medium", "low"} {
		got := normalizeConfidence(ok)
		if got == nil || *got != ok {
			t.Fatalf("accepted value %q: %v", ok, got)
		}
	}
	if got := normalizeConfidence("certain"); got != nil {
		t.Fatalf("unaccepted value must be nil: %v", got)
	}
}

// --- stories helpers ---

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Fatalf("short text: %q", got)
	}
	if got := truncate("  a   b  ", 100); got != "a b" {
		t.Fatalf("whitespace collapse: %q", got)
	}
	got := truncate(repeatChar('q', 50), 11)
	if got != repeatChar('q', 10)+"…" {
		t.Fatalf("truncated text must end with ellipsis: %q", got)
	}
}

func TestValidateStory(t *testing.T) {
	good := "This is a perfectly good story summary that is long enough to pass validation checks."
	if got := validateStory(good); got != good {
		t.Fatalf("clean story mangled: %q", got)
	}
	// Code fences and surrounding quotes are stripped.
	if got := validateStory("```json\n" + good + "\n```"); got != good {
		t.Fatalf("code fence stripping: %q", got)
	}
	if got := validateStory(`"` + good + `"`); got != good {
		t.Fatalf("quote stripping: %q", got)
	}
	if got := validateStory("too short"); got != "" {
		t.Fatalf("short story must be rejected: %q", got)
	}
	// List-looking stories are rejected.
	listy := "- point one about something\n- point two about something else\n- point three"
	if got := validateStory(listy); got != "" {
		t.Fatalf("list story must be rejected: %q", got)
	}
	// Over-long stories are capped: 799 chars + 3-byte ellipsis.
	if got := validateStory(repeatChar('s', 900)); len(got) != maxStoryChars+2 {
		t.Fatalf("story cap wrong: %d", len(got))
	}
}

// --- cluster helpers ---

func TestClusterKeyHash(t *testing.T) {
	if len(clusterKeyHash("Some Title", "id")) != 16 {
		t.Fatal("hash must be 16 hex chars")
	}
	once, twice := clusterKeyHash("", "item-1"), clusterKeyHash("", "item-1")
	if once != twice {
		t.Fatal("hash must be deterministic")
	}
	if clusterKeyHash("", "item-1") == clusterKeyHash("", "item-2") {
		t.Fatal("distinct ids must hash differently")
	}
	// Empty title falls back to item id; non-empty title ignores it.
	if clusterKeyHash("T", "a") != clusterKeyHash("T", "b") {
		t.Fatal("same title must hash identically")
	}
}

func TestRoundTo(t *testing.T) {
	if got := roundTo(3.14159, 2); got != 3.14 {
		t.Fatalf("roundTo: %v", got)
	}
	if got := roundTo(2.5, 0); got != 3 {
		t.Fatalf("roundTo 0 places: %v", got)
	}
}

// --- fp_news getStr ---

func TestPipelineGetStr(t *testing.T) {
	if got := getStr(map[string]any{}, "k"); got != "" {
		t.Fatalf("missing: %q", got)
	}
	if got := getStr(map[string]any{"k": nil}, "k"); got != "" {
		t.Fatalf("nil: %q", got)
	}
	if got := getStr(map[string]any{"k": " raw "}, "k"); got != " raw " {
		t.Fatalf("string values pass through untouched: %q", got)
	}
	if got := getStr(map[string]any{"k": 42}, "k"); got != "42" {
		t.Fatalf("numeric: %q", got)
	}
}

// --- fetch helpers ---

func TestURLHashEmpty(t *testing.T) {
	if got := urlHash(""); got != "" {
		t.Fatalf("urlHash(\"\") = %q, want empty string", got)
	}
}

func TestIsLongerContent_MultiByteUTF8(t *testing.T) {
	// 10 em-dashes are 30 UTF-8 bytes but only 10 runes; must NOT beat an
	// existing 15-rune body (Postgres length() counts runes, not bytes).
	tenRunes := strings.Repeat("—", 10)
	if isLongerContent(15, tenRunes) {
		t.Fatalf("10 runes (%d bytes) must not be treated as longer than 15 runes", len(tenRunes))
	}
	if !isLongerContent(9, tenRunes) {
		t.Fatal("10 runes must be treated as longer than 9 runes")
	}
}

// --- chunker helpers ---

func TestBuildItemChunks(t *testing.T) {
	// Plain-text-only item (FantasyPros news where content_html is NULL).
	chunks := buildItemChunks("Saquon Barkley Update", "", "Barkley returned to full practice on Wednesday.")
	if len(chunks) != 1 {
		t.Fatalf("text-only item: got %d chunks, want 1", len(chunks))
	}
	want := "Saquon Barkley Update Barkley returned to full practice on Wednesday."
	if chunks[0].Text != want {
		t.Errorf("text-only chunk = %q, want %q", chunks[0].Text, want)
	}

	// Empty HTML container with no plain text yields 0 chunks.
	if empty := buildItemChunks("Empty", "<div><p>   </p></div>", ""); len(empty) != 0 {
		t.Errorf("empty HTML: got %d chunks, want 0", len(empty))
	}

	// Nested HTML splits by heading.
	nested := "<main><article><h2>Overview</h2><p>First.</p><h2>Impact</h2><p>Second.</p></article></main>"
	htmlChunks := buildItemChunks("Report", nested, "")
	if len(htmlChunks) != 2 {
		t.Fatalf("nested HTML: got %d chunks, want 2", len(htmlChunks))
	}
}

// --- enricher helpers ---

func TestExtractTopics_WordBoundaries(t *testing.T) {
	// Substring traps ("ir" in first/third, "out" in about/route, "add" in
	// madden/address, "dc" in podcast/broadcast, "td" in outdated) must not
	// trigger false-positive topics.
	traps := "Our first and third podcast broadcast talks about route running, madden ratings, address details, and outdated notes."
	if got := extractTopics(traps, ""); len(got) != 0 {
		t.Fatalf("substring traps produced false-positive topics: %v", got)
	}

	// Whole-word short tokens MUST match.
	matched := "Placed on IR and ruled out; add his backup off waivers after the DC gave up a TD."
	got := extractTopics(matched, "")
	set := make(map[string]bool, len(got))
	for _, topic := range got {
		set[topic] = true
	}
	for _, want := range []string{"injury", "waiver wire", "coaching", "performance"} {
		if !set[want] {
			t.Errorf("missing expected topic %q in %v", want, got)
		}
	}
}

func TestExtractTopics_InflectedForms(t *testing.T) {
	for text, want := range map[string]string{
		"Saquon Barkley practiced in full":        "practice",
		"Rookies impress at OTAs":                 "practice",
		"Eagles make two trades":                  "transaction",
		"Aaron Rodgers retired on Monday":         "transaction",
		"Allen threw three TDs":                   "performance",
		"The rushing attack stalls":               "performance",
		"Coaches praise Bijan Robinson":           "coaching",
		"Best matchups for Week 5":                "matchup",
		"Injuries pile up in Dallas":              "injury",
		"Starters and backups at every position":  "depth chart",
		"DFS lineups for the main slate":          "dfs",
		"Top adds of the week":                    "waiver wire",
		"First picks of the night":                "draft",
		"Snap counts from Sunday, by each player": "performance",
	} {
		if got := extractTopics(text, ""); !slices.Contains(got, want) {
			t.Errorf("extractTopics(%q) = %v, want %q in it", text, got, want)
		}
	}
	if got := extractTopics("Jalen Hurts leads the Eagles", ""); len(got) != 0 {
		t.Errorf("a player name must not be a topic: %v", got)
	}
}

func TestClassifyRelevance_PropagatesErrors(t *testing.T) {
	var status int
	var reply string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if status != http.StatusOK {
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()

	e := NewEnricher(nil, llm.New(llm.ProviderOpenAI, srv.URL, "m", "", time.Minute), 1)

	status = http.StatusServiceUnavailable
	reply = `{"error":"overloaded"}`
	if _, err := e.classifyRelevance(context.Background(), "Title", "Summary"); err == nil {
		t.Fatal("expected LLM error to be propagated, got nil")
	}

	status = http.StatusOK
	reply = `{"choices":[{"message":{"content":"YES"}}]}`
	rel, err := e.classifyRelevance(context.Background(), "Title", "Summary")
	if err != nil || !rel {
		t.Fatalf("YES response: rel=%v, err=%v", rel, err)
	}

	reply = `{"choices":[{"message":{"content":"NO"}}]}`
	rel, err = e.classifyRelevance(context.Background(), "Title", "Summary")
	if err != nil || rel {
		t.Fatalf("NO response: rel=%v, err=%v", rel, err)
	}
}

// --- facts prompt ---

func TestFactsPrompt_OccurredAtAndPublishedAt(t *testing.T) {
	pub := time.Date(2026, 9, 10, 15, 30, 0, 0, time.UTC)
	prompt := factsUserPrompt(&factSource{
		title:       "Barkley Injury Update",
		body:        "Saquon Barkley practiced in full.",
		publishedAt: &pub,
	})
	if !strings.Contains(factsSystemPrompt, `"occurredAt"`) {
		t.Errorf("facts prompt missing camelCase occurredAt key: %s", factsSystemPrompt)
	}
	if strings.Contains(factsSystemPrompt, "occurred_at") {
		t.Errorf("facts prompt still contains snake_case occurred_at key: %s", factsSystemPrompt)
	}
	if !strings.Contains(prompt, "2026-09-10T15:30:00Z") {
		t.Errorf("facts prompt missing RFC3339 publishedAt: %s", prompt)
	}

	unknownPrompt := factsUserPrompt(&factSource{title: "T", body: "B"})
	if !strings.Contains(unknownPrompt, "Published at: unknown") {
		t.Errorf("nil publishedAt should render unknown: %s", unknownPrompt)
	}
}

// --- story helpers ---

func TestStoryUserPrompt_IncludesBodyWithSummary(t *testing.T) {
	body := strings.Repeat("Detailed practice report. ", 100)
	title, summary, blank := "Headline", "Short summary here.", " \n"
	prompt := storyUserPrompt(&title, &summary, truncate(body, maxBodyCharsStory), []string{"- Fact 1"})
	if !strings.Contains(prompt, "Short summary here.") {
		t.Error("story prompt missing summary")
	}
	if !strings.Contains(prompt, "Detailed practice report.") {
		t.Error("story prompt omitted body excerpt when summary was present")
	}

	want := "Item title: (untitled)\nSummary: (no summary)\nBody excerpt: (no body excerpt)\nAtomic facts:\n\n"
	for _, field := range []*string{nil, &blank} {
		if got := storyUserPrompt(field, field, "", nil); got != want {
			t.Errorf("prompt without fields = %q, want %q", got, want)
		}
	}
}

func TestValidateStory_PreservesValidQuotesAndRuneTruncation(t *testing.T) {
	quoted := `Coach said Saquon Barkley is "ready to roll" and called him "explosive."`
	if got := validateStory(quoted); got != quoted {
		t.Errorf("valid closing quote was stripped:\n  got:  %q\n  want: %q", got, quoted)
	}

	singleWrapped := `'Saquon Barkley returned to full practice on Wednesday and is set to start.'`
	wantSingle := `Saquon Barkley returned to full practice on Wednesday and is set to start.`
	if got := validateStory(singleWrapped); got != wantSingle {
		t.Errorf("wrapping single quotes not unwrapped: got %q, want %q", got, wantSingle)
	}

	// 800 multi-byte runes (2400 bytes) must NOT be truncated (under 800-rune cap).
	exactRunes := strings.Repeat("—", maxStoryChars)
	if got := validateStory(exactRunes); got != exactRunes {
		t.Errorf("exact %d-rune story was truncated: got %d runes", maxStoryChars, utf8.RuneCountInString(got))
	}

	// 850 multi-byte runes must truncate cleanly to maxStoryChars runes (799 + ellipsis).
	overRunes := strings.Repeat("—", maxStoryChars+50)
	got := validateStory(overRunes)
	if !utf8.ValidString(got) {
		t.Fatal("truncated story has invalid UTF-8")
	}
	if rc := utf8.RuneCountInString(got); rc != maxStoryChars {
		t.Errorf("truncated rune count = %d, want %d", rc, maxStoryChars)
	}
}

func TestStripWrappingQuotes(t *testing.T) {
	tests := map[string]string{
		`"Allen is out."`: `Allen is out.`,
		`"Coach said Barkley is "ready to roll" for Sunday."`:      `Coach said Barkley is "ready to roll" for Sunday.`,
		`"Coach on Barkley: "He is ready.""`:                       `Coach on Barkley: "He is ready."`,
		`'Saquon Barkley isn't practicing and won't play Sunday.'`: `Saquon Barkley isn't practicing and won't play Sunday.`,
		`"Ready to roll," the coach said. "No doubt."`:             `"Ready to roll," the coach said. "No doubt."`,
		`'I'm ready,' he said. 'No doubt.'`:                        `'I'm ready,' he said. 'No doubt.'`,
		`Barkley is "ready to roll"`:                               `Barkley is "ready to roll"`,
		`"`:                                                        `"`,
	}
	for in, want := range tests {
		if got := stripWrappingQuotes(in); got != want {
			t.Errorf("stripWrappingQuotes(%s) = %s, want %s", in, got, want)
		}
	}
}

// --- body fetcher helpers ---

func TestBodyFetcher_StatusAndContentType(t *testing.T) {
	statusCases := []struct {
		code int
		want bodyFetchOutcome
	}{
		{http.StatusOK, bodyOutcomeFetched},
		{http.StatusTooManyRequests, bodyOutcomeRetry},
		{http.StatusRequestTimeout, bodyOutcomeRetry},
		{http.StatusInternalServerError, bodyOutcomeRetry},
		{http.StatusBadGateway, bodyOutcomeRetry},
		{http.StatusServiceUnavailable, bodyOutcomeRetry},
		{http.StatusNotFound, bodyOutcomePermanent},
		{http.StatusForbidden, bodyOutcomePermanent},
		{http.StatusGone, bodyOutcomePermanent},
	}
	for _, tc := range statusCases {
		if got := classifyBodyHTTPStatus(tc.code); got != tc.want {
			t.Errorf("classifyBodyHTTPStatus(%d) = %v, want %v", tc.code, got, tc.want)
		}
	}

	for _, ok := range []string{"text/html", "text/html; charset=utf-8", "TEXT/PLAIN", "application/xhtml+xml"} {
		if !isHTMLContentType(ok) {
			t.Errorf("isHTMLContentType(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "application/pdf", "image/png", "application/json", "application/octet-stream"} {
		if isHTMLContentType(bad) {
			t.Errorf("isHTMLContentType(%q) = true, want false", bad)
		}
	}

	if shouldSkipBody(bodyOutcomeRetry, 1) || shouldSkipBody(bodyOutcomeRetry, 2) {
		t.Error("transient failure below maxBodyAttempts must retry")
	}
	if !shouldSkipBody(bodyOutcomeRetry, maxBodyAttempts) {
		t.Error("transient failure at maxBodyAttempts must skip")
	}
	if !shouldSkipBody(bodyOutcomePermanent, 1) {
		t.Error("permanent failure on first attempt must skip")
	}
}

func TestBodyFetcher_FetchArticleHTML(t *testing.T) {
	longHTML := "<html><body><article><p>" + strings.Repeat("Saquon Barkley practiced in full today. ", 25) + "</p></article></body></html>"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(longHTML))
		case "/pdf":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write([]byte(strings.Repeat("%PDF-1.7 ", 100)))
		case "/503":
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/429":
			w.Header().Set("Retry-After", "60") // too long to wait, so the client does not retry
			w.WriteHeader(http.StatusTooManyRequests)
		case "/404":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	// The default client refuses the test server's loopback address.
	bf := &BodyFetcher{client: srv.Client()}

	if body, outcome := bf.fetchArticleHTML(context.Background(), srv.URL+"/ok"); outcome != bodyOutcomeFetched || body == "" {
		t.Errorf("/ok: outcome=%v len=%d, want fetched", outcome, len(body))
	}
	if _, outcome := bf.fetchArticleHTML(context.Background(), srv.URL+"/pdf"); outcome != bodyOutcomePermanent {
		t.Errorf("/pdf: outcome=%v, want permanent", outcome)
	}
	if _, outcome := bf.fetchArticleHTML(context.Background(), srv.URL+"/503"); outcome != bodyOutcomeRetry {
		t.Errorf("/503: outcome=%v, want retry", outcome)
	}
	if _, outcome := bf.fetchArticleHTML(context.Background(), srv.URL+"/429"); outcome != bodyOutcomeRetry {
		t.Errorf("/429: outcome=%v, want retry", outcome)
	}
	if _, outcome := bf.fetchArticleHTML(context.Background(), srv.URL+"/404"); outcome != bodyOutcomePermanent {
		t.Errorf("/404: outcome=%v, want permanent", outcome)
	}
	if _, outcome := bf.fetchArticleHTML(context.Background(), "https://www.espn.com/nfl/story"); outcome != bodyOutcomePermanent {
		t.Errorf("bot-blocked host: outcome=%v, want permanent", outcome)
	}
}

// Postgres rejects text that is not valid UTF-8.
func TestDecodePage(t *testing.T) {
	tests := []struct{ name, page, contentType, want string }{
		{"UTF-8", "Barkley\u2019s status", "text/html", "Barkley\u2019s status"},
		{"declared windows-1252", "Barkley\x92s status", "text/html; charset=windows-1252", "Barkley\u2019s status"},
		{"undeclared windows-1252", "Barkley\x92s status", "text/html", "Barkley\u2019s status"},
		{"UTF-8 cut off inside a character", "Barkley \xe2\x80", "text/html; charset=utf-8", "Barkley \uFFFD"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decodePage([]byte(tt.page), tt.contentType); got != tt.want {
				t.Errorf("decodePage() = %q, want %q", got, tt.want)
			}
		})
	}
}
