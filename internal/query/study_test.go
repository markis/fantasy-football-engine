package query

import (
	"strings"
	"testing"
)

func TestFeedText(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("Bijan Robinson é ", 40))
	const inTheMiddle = "Coach: visit RotoWire.com for more analysis on this update. Then the article goes on."
	for description, want := range map[string]string{
		`<img src="a.jpg"><p>Injuries &amp; <b>moves</b>.</p>`:                               "Injuries & moves.",
		"Jones was elevated Saturday.  Visit RotoWire.com for more analysis on this update.": "Jones was elevated Saturday.",
		"<p>Five players to stash ... <a href=\"https://x.test\">read more »</a></p>":        "Five players to stash ...",
		"Ten sleepers. The post <a href=\"/a\">Ten sleepers</a> appeared first on 4for4.":    "Ten sleepers.",
		inTheMiddle:            inTheMiddle,
		long:                   strings.TrimSpace(strings.Repeat("Bijan Robinson é ", 22)) + "…", // 400 bytes end in the next word
		strings.Repeat("a", 3): "aaa",
		"":                     "",
	} {
		if got := feedText(description); got != want {
			t.Errorf("feedText(%.60q) = %q, want %q", description, got, want)
		}
	}
	if got := feedText(strings.Repeat("é", 500)); got != strings.Repeat("é", feedTextLimit/2)+"…" {
		t.Errorf("a text without spaces becomes %q", got)
	}
}

func TestStoryMentionsFallsBackToHeadline(t *testing.T) {
	irving := &studyPlayer{id: "2", name: "Bucky Irving", position: "RB", team: "TB", leagues: []string{"Alpha"}}
	index := newPlayerIndex([]*studyPlayer{irving})

	mentions := storyMentions("Bucky Irving ruled out for Week 17", nil, index)
	if len(mentions.players) != 1 || mentions.players[0] != irving {
		t.Fatalf("players = %v, want [Bucky Irving]", mentions.players)
	}
	if mentions.signals[irving]&signalInjury == 0 {
		t.Errorf("signals = %v, want injury", mentions.signals[irving].names())
	}
	if tier := mentions.findTier(); tier != tierMine {
		t.Errorf("tier = %q, want %q", tier, tierMine)
	}
}
