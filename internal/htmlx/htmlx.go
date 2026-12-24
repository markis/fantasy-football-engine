// Package htmlx provides HTML text extraction and heading-aware chunking utilities.
package htmlx

import (
	stdhtml "html"
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

// boilerplateSelector matches non-content HTML boilerplate elements removed
// during article HTML cleaning and plain-text extraction.
const boilerplateSelector = "script, style, nav, header, footer, aside, noscript, svg"

var (
	tagRe   = regexp.MustCompile(`<[^>]+>`)
	spaceRe = regexp.MustCompile(`\s+`)

	// fallbackDropRe matches comments and whole non-prose elements in HTML that
	// has no parse tree. It leaves out nav, header, footer and aside: in broken
	// HTML a missing end tag would make the match swallow the article.
	fallbackDropRe = regexp.MustCompile(`(?is)<!--.*?-->|` + elementPattern("script") + `|` +
		elementPattern("style") + `|` + elementPattern("noscript") + `|` + elementPattern("svg"))

	// blockTags is the set of HTML elements that introduce whitespace
	// boundaries so adjacent blocks do not concatenate without separation.
	blockTags = map[string]bool{
		"address": true, "article": true, "aside": true, "blockquote": true,
		"br": true, "button": true, "caption": true, "center": true,
		"dd": true, "details": true, "dialog": true, "div": true, "dl": true,
		"dt": true, "fieldset": true, "figcaption": true, "figure": true,
		"footer": true, "form": true, "h1": true, "h2": true, "h3": true,
		"h4": true, "h5": true, "h6": true, "header": true, "hgroup": true,
		"hr": true, "img": true, "label": true, "legend": true, "li": true,
		"main": true, "menu": true, "nav": true, "ol": true, "option": true,
		"p": true, "pre": true, "section": true, "select": true,
		"summary": true, "table": true, "tbody": true, "td": true,
		"tfoot": true, "th": true, "thead": true, "tr": true, "ul": true,
	}

	// skipTextTags is the set of non-prose elements whose text content must
	// never be emitted into extracted text or chunks.
	skipTextTags = map[string]bool{
		"script": true, "style": true, "noscript": true, "svg": true,
	}

	// rawTextTags is the set of elements whose content the parser keeps as one
	// text node with literal markup. After an iframe without an end tag that is
	// the rest of the article, so the text is cleaned and not dropped.
	rawTextTags = map[string]bool{
		"iframe": true, "noembed": true, "noframes": true, "textarea": true,
	}
)

// elementPattern returns a pattern for an element with all its content. The
// start tag must not end in "/>": a self-closed <svg/> has no end tag, and the
// match would run on to the end tag of the next one.
func elementPattern(tag string) string {
	return `<` + tag + `(?:\s(?:[^>]*[^>/])?)?>.*?</` + tag + `\s*>`
}

// dropBoilerplate replaces every boilerplate element with a space, so that the
// text before and after a removed element does not run together.
func dropBoilerplate(doc *goquery.Document) {
	doc.Find(boilerplateSelector).ReplaceWithHtml(" ")
}

// ExtractText extracts clean plain text from HTML, removing boilerplate
// elements (scripts, styles, nav, header, footer, aside, noscript, svg),
// unescaping HTML entities, and preserving spacing across block boundaries.
func ExtractText(htmlStr string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil || doc == nil {
		return normalizeSpace(stripMarkup(htmlStr))
	}
	dropBoilerplate(doc)
	root := doc.Find("body")
	if root.Length() == 0 {
		root = doc.Selection
	}
	var b strings.Builder
	for _, node := range root.Nodes {
		writeNodeText(&b, node)
	}
	return normalizeSpace(b.String())
}

// ExtractMainHTML returns cleaned article HTML with non-content boilerplate
// (script, style, nav, header, footer, aside, noscript, svg) stripped.
func ExtractMainHTML(htmlStr string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil || doc == nil {
		return strings.TrimSpace(fallbackDropRe.ReplaceAllString(htmlStr, " "))
	}
	dropBoilerplate(doc)
	body := doc.Find("body")
	if body.Length() > 0 {
		if out, htmlErr := body.Html(); htmlErr == nil {
			return strings.TrimSpace(out)
		}
	}
	out, htmlErr := doc.Html()
	if htmlErr != nil {
		return htmlStr
	}
	return strings.TrimSpace(out)
}

// StripTags replaces tags with spaces and collapses whitespace. Unlike
// ExtractText it does not parse the HTML: entities stay encoded and the content
// of scripts and styles stays in. It is for the text of feed entries, which can
// be whole articles, and for fingerprints, which have to stay comparable with
// the stored ones.
func StripTags(s string) string {
	s = tagRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

// stripMarkup returns the text of HTML that has no parse tree, such as a page
// that the parser rejects because it is nested over 512 elements deep.
func stripMarkup(s string) string {
	s = fallbackDropRe.ReplaceAllString(s, " ")
	return stdhtml.UnescapeString(tagRe.ReplaceAllString(s, " "))
}

// nodeText returns the text of a text node, without the literal markup that the
// parser leaves in elements such as iframe.
func nodeText(n *html.Node) string {
	if n.Parent != nil && rawTextTags[n.Parent.Data] {
		return stripMarkup(n.Data)
	}
	return n.Data
}

// touchesPrevElement reports whether an element directly follows another one,
// as in <span>Josh Allen</span><span>QB</span>. Pages separate such labels with
// CSS, so the extracted text needs a space between them.
func touchesPrevElement(n *html.Node) bool {
	if n.Type != html.ElementNode {
		return false
	}
	prev := n.PrevSibling
	for prev != nil && prev.Type == html.CommentNode {
		prev = prev.PrevSibling
	}
	return prev != nil && prev.Type == html.ElementNode
}

// writeNodeText recursively appends text from n into b, inserting spaces at
// block element boundaries and between touching elements, and skipping
// non-prose elements.
func writeNodeText(b *strings.Builder, n *html.Node) {
	if n == nil {
		return
	}
	switch n.Type {
	case html.TextNode:
		b.WriteString(nodeText(n))
	case html.ElementNode:
		tag := strings.ToLower(n.Data)
		if skipTextTags[tag] {
			b.WriteByte(' ')
			return
		}
		isBlock := blockTags[tag]
		if isBlock || touchesPrevElement(n) {
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeNodeText(b, c)
		}
		if isBlock {
			b.WriteByte(' ')
		}
	case html.DocumentNode:
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			writeNodeText(b, c)
		}
	case html.ErrorNode, html.CommentNode, html.DoctypeNode, html.RawNode:
		return
	}
}

// normalizeSpace collapses all Unicode whitespace runs (including &nbsp;)
// into single ASCII spaces and trims leading/trailing whitespace.
func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
