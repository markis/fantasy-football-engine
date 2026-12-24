package htmlx

import "testing"

// Stored simhash fingerprints depend on this exact output, so entities and
// non-breaking spaces stay as they are.
func TestStripTags(t *testing.T) {
	for in, want := range map[string]string{
		"":                           "",
		"  a\t\tb  ":                 "a b",
		"<p>Hello <b>world</b>!</p>": "Hello world !",
		"<p>Josh Allen&nbsp;(knee)\u00a0is <b>OUT</b>\n for  Week 5.</p>": "Josh Allen&nbsp;(knee)\u00a0is OUT for Week 5.",
		"<ul><li>one</li><li>two</li></ul>":                               "one two",
		"4 < 5 and no tag":                                                "4 < 5 and no tag",
		"<div><p>nested <a href=\"/x\">link <em>text</em></a></p></div>":  "nested link text",
	} {
		if got := StripTags(in); got != want {
			t.Errorf("StripTags(%q) = %q, want %q", in, got, want)
		}
	}
}
