package htmlx

import (
	"strings"
	"testing"
)

func TestExtractMainHTML_StripsBoilerplate(t *testing.T) {
	page := `<!doctype html>
<html>
<head><title>Site</title><style>.x{color:red}</style></head>
<body>
  <header><div class="logo">Sports Site</div></header>
  <nav><a href="/">Home</a><a href="/nfl">NFL</a></nav>
  <main>
    <article>
      <h2>Injury Update</h2>
      <p>Saquon Barkley returned to full practice.</p>
    </article>
  </main>
  <aside><p>Sponsored fantasy ad</p></aside>
  <footer><p>Copyright 2026</p></footer>
  <script>console.log("tracker")</script>
  <noscript>Enable JavaScript</noscript>
  <svg><path d="M0 0"></path></svg>
</body>
</html>`

	got := ExtractMainHTML(page)
	for _, forbidden := range []string{
		"Sports Site", "Home", "Sponsored fantasy ad", "Copyright 2026",
		"tracker", "Enable JavaScript", "<svg", "<nav", "<header", "<footer",
		"<aside", "<script", "<style", "<noscript",
	} {
		if strings.Contains(got, forbidden) {
			t.Errorf("ExtractMainHTML kept boilerplate %q in %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "Injury Update") || !strings.Contains(got, "Saquon Barkley returned to full practice.") {
		t.Errorf("ExtractMainHTML dropped main content: %q", got)
	}
}

func TestExtractText_EntitiesAndBlockSpacing(t *testing.T) {
	doc := `
	<html>
	<head><title>Ignored Head Title</title><style>p{}</style></head>
	<body>
		<nav>Menu Item</nav>
		<header>Top Banner</header>
		<main>
			<p>Tom &amp; Jerry&#39;s &mdash; &quot;big&quot; game.</p>
			<p>Second paragraph follows.<br>After line break.</p>
			<ul><li>First&nbsp;item</li><li>Second item</li></ul>
			<p>Christian <strong>McCaffrey</strong> scored.</p>
		</main>
		<aside>Sidebar Ad</aside>
		<footer>Footer Links</footer>
		<script>alert("no")</script>
		<svg><text>Icon</text></svg>
		<noscript>No JS</noscript>
	</body>
	</html>`

	got := ExtractText(doc)
	want := `Tom & Jerry's — "big" game. Second paragraph follows. After line break. First item Second item Christian McCaffrey scored.`
	if got != want {
		t.Fatalf("ExtractText() =\n  %q\nwant:\n  %q", got, want)
	}
}

func TestExtractText_EmptyAndWhitespace(t *testing.T) {
	if got := ExtractText("<div>  <p>&nbsp;</p><script>x()</script> </div>"); got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
}

func TestExtractText_KeepsNeighborsApart(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"touching inline elements": {
			`<p><span>Josh Allen</span><span>QB</span><!-- x --><span>BUF</span></p>`, "Josh Allen QB BUF",
		},
		"removed boilerplate": {`<div>First part.<aside>Ad</aside>Second part.</div>`, "First part. Second part."},
		"form labels":         {`<label>Week</label>5<button>Share</button>Save`, "Week 5 Share Save"},
		"details":             {`<details><summary>Injury report</summary>Allen is out.</details>`, "Injury report Allen is out."},
		"image between words": {`<p>Allen<img src="x.png">Diggs</p>`, "Allen Diggs"},
		// Inline elements next to plain text stay joined: they can be part of a word.
		"inline element in a word": {`<p><span>S</span>aquon <b>Barkley</b>, 1<sup>st</sup> team</p>`, "Saquon Barkley, 1st team"},
	} {
		if got := ExtractText(tc.doc); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// The parser keeps the content of an iframe as literal markup. After a
// self-closed one that is the rest of the article, which must not get lost.
func TestExtractText_CleansRawTextElements(t *testing.T) {
	tests := map[string]string{
		`<p>Intro.</p><iframe src="x"><p>No iframes.</p></iframe><p>Outro.</p>`:            "Intro. No iframes. Outro.",
		`<p>Intro.</p><iframe src="x"/><p>Allen &amp; Cook play.</p><script>x()</script>`:  "Intro. Allen & Cook play.",
		`<p>Intro.</p><textarea><b>note</b></textarea><noembed><i>old</i></noembed>`:       "Intro. note old",
		`<p>Intro.</p><iframe><span data-type="bookmark" class="x"></span></iframe>Outro.`: "Intro. Outro.",
	}
	for doc, want := range tests {
		if got := ExtractText(doc); got != want {
			t.Errorf("ExtractText(%q) = %q, want %q", doc, got, want)
		}
		chunks := SplitByHeadings(doc, "")
		if len(chunks) != 1 || chunks[0].Text != want {
			t.Errorf("SplitByHeadings(%q) = %+v, want text %q", doc, chunks, want)
		}
	}
}

// The parser rejects pages nested over 512 elements deep, which unclosed tags
// can cause. The fallback must not store scripts and styles as article text.
func TestTooDeepPage_FallbackDropsScripts(t *testing.T) {
	page := `<head><style>.x{color:red}</style><script>var tracker = "<div>";</script></head><body><header>` +
		strings.Repeat("<div>", 600) + `<svg class="icon"/><p>Allen is <!-- hidden --> out.</p>` +
		`<svg class="icon"><title>Share</title></svg></body>`
	if got := ExtractText(page); got != "Allen is out." {
		t.Errorf("ExtractText() = %q", got)
	}
	if got := ExtractMainHTML(page); strings.Contains(got, "tracker") || strings.Contains(got, "color:red") {
		t.Errorf("ExtractMainHTML kept script or style: %.120q", got)
	}
}
