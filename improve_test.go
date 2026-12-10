package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/sloccy/ollamail-aws/db"
	"github.com/sloccy/ollamail-aws/llm"
)

func TestBorrowNegatives(t *testing.T) {
	ex := func(mid string, account int64) db.PromptExample {
		return db.PromptExample{PromptID: 2, AccountID: account, MessageID: mid, Sender: mid, Verdict: db.VerdictConfirmedPositive}
	}
	byRule := [][]db.PromptExample{
		{ex("a1", 1), ex("a2", 1), ex("own", 1)},
		{ex("b1", 1), ex("a1", 1), ex("other-account", 2)},
	}
	p := db.Prompt{ID: 9, AccountID: new(int64(1))}
	own := map[string]bool{"own": true}

	got := borrowNegatives(p, own, byRule, 10)
	ids := make([]string, 0, len(got))
	for _, g := range got {
		ids = append(ids, g.MessageID)
		if g.PromptID != 9 || g.Verdict != db.VerdictConfirmedNegative || g.Missed || !g.Borrowed {
			t.Errorf("borrowed row = %+v", g)
		}
	}
	if want := []string{"a1", "b1", "a2"}; !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
	if got := borrowNegatives(p, own, byRule, 2); len(got) != 2 {
		t.Errorf("budget 2 gave %d", len(got))
	}
	if got := borrowNegatives(p, own, byRule, -1); len(got) != 0 {
		t.Errorf("negative budget gave %d", len(got))
	}
	if got := borrowNegatives(db.Prompt{ID: 9}, own, byRule, 10); len(got) != 4 {
		t.Errorf("global rule should take every account, got %d", len(got))
	}
}

func TestBuildReplayFeedbackTurnFlagsBloat(t *testing.T) {
	replay := llm.ReplayResult{Total: 2, Passed: 1}
	long := buildReplayFeedbackTurn("one two", "one two three four", replay, nil, nil)
	if !strings.Contains(long, "4 words against the original's 2") {
		t.Errorf("missing length note: %s", long)
	}
	if short := buildReplayFeedbackTurn("one two", "one two three", replay, nil, nil); strings.Contains(short, "words against") {
		t.Errorf("unexpected length note: %s", short)
	}
}
