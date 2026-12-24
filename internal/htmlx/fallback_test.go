package htmlx

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// tooDeep wraps content in more elements than the parser accepts.
func tooDeep(content string) string {
	return strings.Repeat("<div>", 600) + content + strings.Repeat("</div>", 600)
}

func TestSplitByHeadings_TooDeepPageBecomesOneChunk(t *testing.T) {
	page := tooDeep("<script>track()</script><h2>Injuries</h2><p>Allen &amp; Cook sat out.</p>")
	const text = "Injuries Allen & Cook sat out."
	for title, want := range map[string]string{"Week 5\n": "Week 5 " + text, "": text} {
		got := SplitByHeadings(page, title)
		if len(got) != 1 {
			t.Fatalf("title %q: got %d chunks, want 1", title, len(got))
		}
		if got[0].Text != want || got[0].Heading != "" || got[0].Prefix != strings.TrimSpace(title) {
			t.Errorf("title %q: got %+v, want text %q", title, got[0], want)
		}
	}
	if got := SplitByHeadings(tooDeep("<script>track()</script>"), "Week 5"); got != nil {
		t.Errorf("page without text gave %+v", got)
	}
}

func TestSplitByHeadings_WithoutArticleTitle(t *testing.T) {
	got := SplitByHeadings("<!-- ad --><p>Intro.</p><h2>Injuries</h2><p>Allen sat out.</p>", "")
	if len(got) != 2 {
		t.Fatalf("got %+v, want 2 chunks", got)
	}
	if got[0].Text != "Intro." || got[1].Text != "Injuries Allen sat out." {
		t.Errorf("got %q and %q", got[0].Text, got[1].Text)
	}
}

func TestSplitByHeadings_SkipsNonProse(t *testing.T) {
	got := SplitByHeadings("<h2>In<svg><text>icon</text></svg>juries</h2><p>Allen<style>p{}</style>sat<!-- ad --> out.</p>", "T")
	if len(got) != 1 || got[0].Text != "T > In juries Allen sat out." {
		t.Errorf("got %+v", got)
	}
}

// Whatever way a long text is split, no words may be lost and no chunk may be
// longer than the limit.
func TestSplitLongChunks_KeepsAllText(t *testing.T) {
	sentences := strings.Repeat("Allen sat out. ", 500)
	giant := strings.Repeat("ä", MaxChunkChars)
	for name, chunk := range map[string]Chunk{
		"no prefix":               {Text: strings.TrimSpace(sentences)},
		"no prefix, one sentence": {Text: giant},
		"heading as prefix":       {Heading: "Injuries", Text: "Injuries " + sentences},
		"giant after sentences":   {Prefix: "T", Text: "T " + sentences + giant},
		"nothing but the prefix":  {Prefix: giant, Text: giant},
	} {
		t.Run(name, func(t *testing.T) {
			prefix := chunk.Prefix
			if prefix == "" {
				prefix = chunk.Heading
			}
			want := strings.TrimPrefix(chunk.Text, prefix)
			if want == "" {
				want = chunk.Text
			}
			var got strings.Builder
			chunks := SplitLongChunks([]Chunk{chunk})
			for i, c := range chunks {
				if len(c.Text) > MaxChunkChars || !utf8.ValidString(c.Text) {
					t.Errorf("chunk %d has %d bytes, valid UTF-8: %v", i, len(c.Text), utf8.ValidString(c.Text))
				}
				if c.Heading != chunk.Heading || !strings.HasPrefix(c.Text, c.Prefix) {
					t.Errorf("chunk %d lost its context: heading %q, prefix %q", i, c.Heading, c.Prefix)
				}
				got.WriteString(strings.TrimPrefix(c.Text, c.Prefix))
			}
			if len(chunks) < 2 {
				t.Errorf("got %d chunks, want the text split", len(chunks))
			}
			squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
			if squeeze(got.String()) != squeeze(want) {
				t.Errorf("text changed: got %d bytes, want %d", len(squeeze(got.String())), len(squeeze(want)))
			}
		})
	}
}
