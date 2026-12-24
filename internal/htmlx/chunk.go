package htmlx

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"

	"ff-engine/internal/util"
)

// Chunk is a section of an article split at heading boundaries.
type Chunk struct {
	Heading string
	Text    string
	// Prefix is the "{articleTitle}" or "{articleTitle} > {heading}" context
	// prepended to Text. Set by SplitByHeadings; callers constructing chunks
	// directly should set it so SplitLongChunks can re-apply it to sub-chunks.
	Prefix string
}

// headingTags is the set of HTML tags that start a new chunk.
var headingTags = map[string]bool{
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
}

// MaxChunkChars is the per-chunk character budget. Chunks exceeding this are
// further split at sentence boundaries so each sub-chunk gets its own full
// embedding instead of being truncated by the embedder's 7000-char cap.
const (
	MaxChunkChars  = 6000
	maxPrefixBytes = MaxChunkChars / 4
)

type headingSplitter struct {
	articleTitle   string
	currentHeading string
	currentBuf     strings.Builder
	// carried holds the headings of sections without text, in page order.
	carried string
	chunks  []Chunk
}

// flush ends the current section and turns it into a chunk. A section without
// text, such as a ranking entry that is only a heading, gets no chunk of its
// own: its heading becomes part of the next chunk's text.
func (hs *headingSplitter) flush() {
	text := normalizeSpace(hs.currentBuf.String())
	hs.currentBuf.Reset()
	if text == "" {
		if !strings.EqualFold(hs.currentHeading, strings.TrimSpace(hs.articleTitle)) {
			hs.carried = strings.TrimSpace(hs.carried + " " + hs.currentHeading)
		}
		return
	}
	text = strings.TrimSpace(hs.carried + " " + text)
	hs.carried = ""
	prefix := buildPrefix(hs.articleTitle, hs.currentHeading)
	fullText := text
	if prefix != "" {
		fullText = prefix + " " + text
	}
	hs.chunks = append(hs.chunks, Chunk{
		Heading: hs.currentHeading,
		Text:    fullText,
		Prefix:  prefix,
	})
}

// finish ends the last section. Headings after the last text have no next
// chunk to go to, so they are added to the end of the last one.
func (hs *headingSplitter) finish() {
	hs.flush()
	if hs.carried != "" && len(hs.chunks) > 0 {
		hs.chunks[len(hs.chunks)-1].Text += " " + hs.carried
	}
}

func (hs *headingSplitter) walk(n *html.Node) {
	if n == nil {
		return
	}
	switch n.Type {
	case html.TextNode:
		hs.currentBuf.WriteString(nodeText(n))
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if skipTextTags[tag] {
			hs.currentBuf.WriteByte(' ')
			return
		}
		if headingTags[tag] {
			hs.flush()
			var hb strings.Builder
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				writeNodeText(&hb, c)
			}
			hs.currentHeading = normalizeSpace(hb.String())
			return
		}
		isBlock := blockTags[tag]
		if isBlock || touchesPrevElement(n) {
			hs.currentBuf.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			hs.walk(c)
		}
		if isBlock {
			hs.currentBuf.WriteByte(' ')
		}
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			hs.walk(c)
		}
	case html.ErrorNode, html.CommentNode, html.DoctypeNode, html.RawNode:
		return
	}
}

func buildPrefix(articleTitle, heading string) string {
	articleTitle = strings.TrimSpace(articleTitle)
	heading = strings.TrimSpace(heading)
	switch {
	case articleTitle != "" && heading != "":
		return fmt.Sprintf("%s > %s", articleTitle, heading)
	case heading != "":
		return heading
	default:
		return articleTitle
	}
}

// SplitByHeadings parses HTML and splits it into chunks at heading tags
// (h1–h6), recursively walking nested containers (<div>, <article>, <main>,
// <section>, etc.) and preserving whitespace across block element boundaries.
// Each chunk's Text is prefixed with "{articleTitle} > {heading}" (or just
// "{articleTitle}" for the intro chunk before the first heading). Articles
// with no headings produce a single chunk containing the full text.
func SplitByHeadings(htmlStr, articleTitle string) []Chunk {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil || doc == nil {
		return singleChunk(htmlStr, articleTitle)
	}

	root := doc.Find("body")
	if root.Length() == 0 {
		root = doc.Selection
	}

	splitter := &headingSplitter{articleTitle: articleTitle}
	for _, node := range root.Nodes {
		splitter.walk(node)
	}
	splitter.finish()

	if len(splitter.chunks) == 0 {
		return singleChunk(htmlStr, articleTitle)
	}
	return SplitLongChunks(splitter.chunks)
}

func singleChunk(text, articleTitle string) []Chunk {
	clean := strings.TrimSpace(ExtractText(text))
	if clean == "" {
		return nil
	}
	prefix := strings.TrimSpace(articleTitle)
	fullText := clean
	if prefix != "" {
		fullText = prefix + " " + clean
	}
	return SplitLongChunks([]Chunk{{Heading: "", Text: fullText, Prefix: prefix}})
}

// SplitLongChunks splits any chunk whose Text exceeds MaxChunkChars into
// multiple sub-chunks at sentence boundaries, preserving the heading and
// prefix on each sub-chunk. Chunks at or under the cap are returned unchanged.
func SplitLongChunks(chunks []Chunk) []Chunk {
	out := make([]Chunk, 0, len(chunks))
	for _, c := range chunks {
		if len(c.Text) <= MaxChunkChars {
			out = append(out, c)
			continue
		}
		out = append(out, splitOne(c)...)
	}
	return out
}

func capPrefix(prefix string) string {
	if len(prefix) <= maxPrefixBytes {
		return prefix
	}
	return strings.TrimSpace(util.TruncateRunes(prefix, maxPrefixBytes))
}

func prefixByteOverhead(prefix string) int {
	if prefix == "" {
		return 0
	}
	return len(prefix) + 1
}

// splitOne splits a single oversized chunk at sentence boundaries into
// sub-chunks, each prefixed with the original heading context.
func splitOne(c Chunk) []Chunk {
	origPrefix := c.Prefix
	if origPrefix == "" {
		origPrefix = c.Heading
	}
	rest := c.Text
	// Strip the original prefix from Text before capping prefix length so we
	// don't leave a partial prefix in the body.
	if origPrefix != "" {
		rest = strings.TrimPrefix(rest, origPrefix)
		rest = strings.TrimSpace(rest)
	}
	if rest == "" {
		return hardSplitSentence(c.Heading, "", c.Text)
	}

	prefix := capPrefix(origPrefix)
	sentences := splitSentences(rest)
	var sub []Chunk
	var current strings.Builder
	// Budget for the prefix + space that prepends each sub-chunk's text.
	prefixOverhead := prefixByteOverhead(prefix)
	for _, s := range sentences {
		// If a single sentence itself exceeds the cap, hard-split it,
		// accounting for the prefix overhead on each piece.
		if prefixOverhead+len(s) > MaxChunkChars {
			if current.Len() > 0 {
				sub = appendChunk(sub, c.Heading, prefix, current.String())
				current.Reset()
			}
			sub = append(sub, hardSplitSentence(c.Heading, prefix, s)...)
			continue
		}
		// If adding this sentence would exceed the cap and we already have
		// content, flush the current sub-chunk first.
		if current.Len() > 0 && prefixOverhead+current.Len()+1+len(s) > MaxChunkChars {
			sub = appendChunk(sub, c.Heading, prefix, current.String())
			current.Reset()
		}
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(s)
	}
	if current.Len() > 0 {
		sub = appendChunk(sub, c.Heading, prefix, current.String())
	}
	return sub
}

// hardSplitSentence splits a single sentence longer than the chunk budget
// into fixed-size pieces, each carrying the heading/prefix. Oversized
// prefixes are truncated to maxPrefixBytes so maxBody is always large enough
// to hold complete multi-byte UTF-8 runes without dropping any runes.
func hardSplitSentence(heading, prefix, s string) []Chunk {
	prefix = capPrefix(prefix)
	maxBody := MaxChunkChars - prefixByteOverhead(prefix)
	var sub []Chunk
	for s != "" {
		end := min(maxBody, len(s))
		cut := util.TruncateRunes(s, end)
		if cut == "" {
			// Defensive guard against corrupt/unexpected input so the loop
			// always makes forward progress.
			_, size := utf8.DecodeRuneInString(s)
			if size == 0 {
				size = 1
			}
			s = s[min(size, len(s)):]
			continue
		}
		text := cut
		if prefix != "" {
			text = prefix + " " + cut
		}
		sub = append(sub, Chunk{Heading: heading, Text: text, Prefix: prefix})
		s = s[len(cut):]
	}
	return sub
}

// appendChunk builds a Chunk with the heading/prefix and accumulated text,
// appending to sub only if the text is non-empty.
func appendChunk(sub []Chunk, heading, prefix, text string) []Chunk {
	text = strings.TrimSpace(text)
	if text == "" {
		return sub
	}
	full := text
	if prefix != "" {
		full = prefix + " " + text
	}
	return append(sub, Chunk{Heading: heading, Text: full, Prefix: prefix})
}

// sentenceEndRe matches sentence-ending punctuation followed by whitespace.
var sentenceEndRe = regexp.MustCompile(`[.!?]\s+`)

// splitSentences splits text into sentences at sentence-ending punctuation,
// preserving the punctuation with its sentence.
func splitSentences(text string) []string {
	indices := sentenceEndRe.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return []string{text}
	}
	var sentences []string
	start := 0
	for _, idx := range indices {
		end := idx[1] // include the whitespace after the punctuation
		sentences = append(sentences, strings.TrimSpace(text[start:end]))
		start = end
	}
	if start < len(text) {
		rem := strings.TrimSpace(text[start:])
		if rem != "" {
			sentences = append(sentences, rem)
		}
	}
	return sentences
}
