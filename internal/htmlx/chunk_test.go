package htmlx

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplitByHeadings_MultiHeading(t *testing.T) {
	html := `<h2>Round 1 Approach</h2><p>Target elite running backs.</p><h2>Round 2 Approach</h2><p>Look for value WRs.</p>`
	chunks := SplitByHeadings(html, "Draft Strategy 2026")
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(chunks))
	}
	if chunks[0].Heading != "Round 1 Approach" {
		t.Errorf("chunk[0] heading = %q, want %q", chunks[0].Heading, "Round 1 Approach")
	}
	if chunks[0].Text != "Draft Strategy 2026 > Round 1 Approach Target elite running backs." {
		t.Errorf("chunk[0] text = %q", chunks[0].Text)
	}
	if chunks[1].Heading != "Round 2 Approach" {
		t.Errorf("chunk[1] heading = %q, want %q", chunks[1].Heading, "Round 2 Approach")
	}
	if chunks[1].Text != "Draft Strategy 2026 > Round 2 Approach Look for value WRs." {
		t.Errorf("chunk[1] text = %q", chunks[1].Text)
	}
}

func TestSplitByHeadings_NoHeadings(t *testing.T) {
	html := `<p>Short article with no headings.</p>`
	chunks := SplitByHeadings(html, "Quick Update")
	if len(chunks) != 1 {
		t.Fatalf("got %d chunks, want 1", len(chunks))
	}
	if chunks[0].Heading != "" {
		t.Errorf("heading = %q, want empty", chunks[0].Heading)
	}
	if chunks[0].Text != "Quick Update Short article with no headings." {
		t.Errorf("text = %q", chunks[0].Text)
	}
}

func TestSplitByHeadings_IntroBeforeFirstHeading(t *testing.T) {
	html := `<p>Intro paragraph here.</p><h2>Section A</h2><p>Section A content.</p>`
	chunks := SplitByHeadings(html, "My Article")
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(chunks))
	}
	if chunks[0].Heading != "" {
		t.Errorf("intro chunk heading = %q, want empty", chunks[0].Heading)
	}
	if chunks[0].Text != "My Article Intro paragraph here." {
		t.Errorf("intro chunk text = %q", chunks[0].Text)
	}
	if chunks[1].Heading != "Section A" {
		t.Errorf("chunk[1] heading = %q, want %q", chunks[1].Heading, "Section A")
	}
}

func TestSplitByHeadings_EmptyHTML(t *testing.T) {
	chunks := SplitByHeadings("", "Title")
	if chunks != nil {
		t.Fatalf("expected nil for empty HTML, got %d chunks", len(chunks))
	}
}

func TestSplitByHeadings_MalformedHTML(t *testing.T) {
	html := `<<<not really html>>>`
	chunks := SplitByHeadings(html, "Broken")
	if len(chunks) != 1 {
		t.Fatalf("got %d chunks, want 1 (fallback)", len(chunks))
	}
	if chunks[0].Heading != "" {
		t.Errorf("heading = %q, want empty", chunks[0].Heading)
	}
}

func TestSplitByHeadings_NestedHeadings(t *testing.T) {
	html := `<h2>Top Section</h2><p>Top content.</p><h3>Sub Section</h3><p>Sub content.</p>`
	chunks := SplitByHeadings(html, "Article")
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(chunks))
	}
	if chunks[0].Heading != "Top Section" {
		t.Errorf("chunk[0] heading = %q", chunks[0].Heading)
	}
	if chunks[1].Heading != "Sub Section" {
		t.Errorf("chunk[1] heading = %q", chunks[1].Heading)
	}
}

func TestSplitLongChunks_UnderCap(t *testing.T) {
	chunks := []Chunk{{Heading: "H", Text: "short text"}}
	out := SplitLongChunks(chunks)
	if len(out) != 1 || out[0].Text != "short text" {
		t.Fatalf("unchanged chunk should pass through, got %v", out)
	}
}

func TestSplitLongChunks_SentenceSplit(t *testing.T) {
	// Build a chunk with many short sentences that total > MaxChunkChars.
	var b strings.Builder
	b.WriteString("Title ")
	for i := range 500 {
		b.WriteString("This is sentence number ")
		fmt.Fprintf(&b, "%d. ", i)
	}
	chunks := SplitLongChunks([]Chunk{{Heading: "", Text: b.String(), Prefix: "Title"}})
	if len(chunks) < 2 {
		t.Fatalf("expected multiple sub-chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c.Text) > MaxChunkChars {
			t.Errorf("sub-chunk %d exceeds cap: %d chars", i, len(c.Text))
		}
		if !strings.HasPrefix(c.Text, "Title ") {
			t.Errorf("sub-chunk %d missing prefix: %q", i, c.Text[:20])
		}
	}
}

func TestSplitLongChunks_HeadingPrefix(t *testing.T) {
	var b strings.Builder
	b.WriteString("Article > Section A ")
	for i := range 500 {
		fmt.Fprintf(&b, "Sentence %d goes here. ", i)
	}
	chunks := SplitLongChunks([]Chunk{{Heading: "Section A", Text: b.String(), Prefix: "Article > Section A"}})
	if len(chunks) < 2 {
		t.Fatalf("expected multiple sub-chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if !strings.HasPrefix(c.Text, "Article > Section A ") {
			t.Errorf("sub-chunk missing heading prefix: %q", c.Text[:30])
		}
		if c.Heading != "Section A" {
			t.Errorf("sub-chunk heading = %q, want %q", c.Heading, "Section A")
		}
	}
}

func TestSplitLongChunks_SingleGiantSentence(t *testing.T) {
	long := strings.Repeat("a", MaxChunkChars*2+100)
	chunks := SplitLongChunks([]Chunk{{Heading: "", Text: "Title " + long, Prefix: "Title"}})
	if len(chunks) < 3 {
		t.Fatalf("expected at least 3 sub-chunks for giant run-on, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c.Text) > MaxChunkChars {
			t.Errorf("sub-chunk %d exceeds cap: %d chars", i, len(c.Text))
		}
	}
}

func TestSplitByHeadings_LongArticleNoHeadings(t *testing.T) {
	var b strings.Builder
	for i := range 500 {
		fmt.Fprintf(&b, "<p>Paragraph %d with some content here.</p>", i)
	}
	chunks := SplitByHeadings(b.String(), "Long Article")
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks for long headingless article, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c.Text) > MaxChunkChars {
			t.Errorf("chunk %d exceeds cap: %d chars", i, len(c.Text))
		}
	}
}

func TestSplitLongChunks_GiantSentenceMultiByteRunes(t *testing.T) {
	// A run-on sentence of em-dashes (3-byte runes) must hard-split at rune
	// boundaries — a mid-rune cut produces invalid UTF-8 that Postgres
	// rejects with SQLSTATE 22021.
	long := strings.Repeat("—", MaxChunkChars+500)
	chunks := SplitLongChunks([]Chunk{{Heading: "", Text: "T " + long, Prefix: "T"}})
	if len(chunks) < 2 {
		t.Fatalf("expected multiple sub-chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if !utf8.ValidString(c.Text) {
			t.Errorf("sub-chunk %d contains invalid UTF-8", i)
		}
		if len(c.Text) > MaxChunkChars {
			t.Errorf("sub-chunk %d exceeds cap: %d bytes", i, len(c.Text))
		}
	}
}

func TestSplitByHeadings_NestedContainers(t *testing.T) {
	doc := `
	<main>
		<article>
			<div class="intro">
				<p>Intro end.</p><p>Next paragraph.</p>
			</div>
			<section>
				<h2>Quarterbacks</h2>
				<div class="body">
					<p>Josh <strong>Allen</strong> leads the tier.</p>
					<ul><li>Lamar Jackson</li><li>Jalen Hurts</li></ul>
				</div>
			</section>
			<section>
				<h3>Sleepers</h3>
				<blockquote>Watch Jayden Daniels<br>in Week 1.</blockquote>
			</section>
		</article>
	</main>`

	chunks := SplitByHeadings(doc, "QB Ranks")
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks, want 3: %+v", len(chunks), chunks)
	}
	if chunks[0].Heading != "" || chunks[0].Text != "QB Ranks Intro end. Next paragraph." {
		t.Errorf("chunk[0] = %+v", chunks[0])
	}
	if chunks[1].Heading != "Quarterbacks" ||
		chunks[1].Text != "QB Ranks > Quarterbacks Josh Allen leads the tier. Lamar Jackson Jalen Hurts" {
		t.Errorf("chunk[1] = %+v", chunks[1])
	}
	if chunks[2].Heading != "Sleepers" ||
		chunks[2].Text != "QB Ranks > Sleepers Watch Jayden Daniels in Week 1." {
		t.Errorf("chunk[2] = %+v", chunks[2])
	}
}

func TestSplitByHeadings_EmptyContainerReturnsNil(t *testing.T) {
	if chunks := SplitByHeadings("<div><p>   </p><script>var a=1;</script></div>", "Title"); chunks != nil {
		t.Fatalf("expected nil for empty container HTML, got %+v", chunks)
	}
}

func TestHardSplitSentence_OversizedPrefixPreservesMultiByteRunes(t *testing.T) {
	giantPrefix := strings.Repeat("H", MaxChunkChars+500)
	body := strings.Repeat("—", 2000) // 6000 bytes of 3-byte UTF-8 runes

	chunks := hardSplitSentence("Giant", giantPrefix, body)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple sub-chunks, got %d", len(chunks))
	}

	var reassembled strings.Builder
	for i, c := range chunks {
		if !utf8.ValidString(c.Text) {
			t.Errorf("sub-chunk %d contains invalid UTF-8", i)
		}
		if len(c.Text) > MaxChunkChars {
			t.Errorf("sub-chunk %d exceeds cap: %d bytes", i, len(c.Text))
		}
		if len(c.Prefix) > maxPrefixBytes {
			t.Errorf("sub-chunk %d prefix not capped: %d bytes", i, len(c.Prefix))
		}
		piece := strings.TrimPrefix(c.Text, c.Prefix+" ")
		reassembled.WriteString(piece)
	}
	if reassembled.String() != body {
		t.Errorf("multi-byte runes dropped or corrupted: got %d bytes, want %d bytes", reassembled.Len(), len(body))
	}
}

func TestSplitLongChunks_OversizedHeadingPrefix(t *testing.T) {
	giantPrefix := strings.Repeat("P", MaxChunkChars+200)
	body := strings.Repeat("é", 500) // 1000 bytes of 2-byte UTF-8 runes

	chunks := SplitLongChunks([]Chunk{{
		Heading: giantPrefix,
		Prefix:  giantPrefix,
		Text:    giantPrefix + " " + body,
	}})
	if len(chunks) == 0 {
		t.Fatal("expected at least one chunk")
	}
	for i, c := range chunks {
		if !utf8.ValidString(c.Text) {
			t.Errorf("chunk %d invalid UTF-8", i)
		}
		if len(c.Text) > MaxChunkChars {
			t.Errorf("chunk %d exceeds MaxChunkChars: %d", i, len(c.Text))
		}
		if !strings.Contains(c.Text, "é") {
			t.Errorf("chunk %d dropped multi-byte body runes", i)
		}
	}
}

// A heading without text of its own, such as a ranking entry, must still end
// up in a chunk: search only sees chunks.
func TestSplitByHeadings_HeadingWithoutText(t *testing.T) {
	doc := `<div><p>Week 3 ranks.</p>
		<h3>1. Trey McBride</h3><h3>2. Brock Bowers</h3><h2>Sleepers</h2><p>Watch the waiver wire.</p>
		<h2>Allen ruled out</h2><img src="x.png"></div>`
	chunks := SplitByHeadings(doc, "TE Ranks")
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks, want 2: %+v", len(chunks), chunks)
	}
	if chunks[0].Text != "TE Ranks Week 3 ranks." {
		t.Errorf("chunk[0] = %+v", chunks[0])
	}
	if chunks[1].Heading != "Sleepers" ||
		chunks[1].Text != "TE Ranks > Sleepers 1. Trey McBride 2. Brock Bowers Watch the waiver wire. Allen ruled out" {
		t.Errorf("chunk[1] = %+v", chunks[1])
	}
}

func TestSplitByHeadings_RepeatedArticleTitleIsNotCarried(t *testing.T) {
	chunks := SplitByHeadings(`<h1>QB Ranks</h1><h2>Tier 1</h2><p>Josh Allen.</p>`, "QB Ranks")
	if len(chunks) != 1 || chunks[0].Text != "QB Ranks > Tier 1 Josh Allen." {
		t.Fatalf("chunks = %+v", chunks)
	}
}
