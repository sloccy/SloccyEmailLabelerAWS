package main

import (
	"slices"
	"testing"

	"github.com/sloccy/ollamail-aws/db"
	"github.com/sloccy/ollamail-aws/processor"
)

func TestComputeCategorizationStats(t *testing.T) {
	row := func(acc int64, msg string, prompt int64, name, actions string) db.HistoryStatRow {
		r := db.HistoryStatRow{Timestamp: "2026-07-30 08:00:00", AccountID: acc, MessageID: msg, PromptName: name, Sender: "s@x", Actions: actions}
		if prompt != 0 {
			r.PromptID = new(prompt)
		}
		return r
	}
	st := computeCategorizationStats(
		[]db.HistoryStatRow{
			row(1, "m1", 1, "News", processor.ActionPhraseArchive+", "+processor.ActionPhraseMarkRead),
			row(1, "m1", 2, "Bills", "manual"),
			row(1, "m2", 0, "", "no match"),
			row(2, "m1", 1, "News", processor.ActionPhraseTrash),
			row(2, "m3", 0, "", ""), // recategorized to nothing
		},
		[]db.Prompt{{ID: 1, Name: "News"}, {ID: 3, Name: "Idle"}},
		[]db.ListAccountsSafeRow{{ID: 1, Email: "a@x"}, {ID: 2, Email: "b@x"}},
	)

	if st.Emails != 4 || st.MatchRate != "50%" || st.MultiRate != "50%" {
		t.Errorf("emails=%d match=%s multi=%s", st.Emails, st.MatchRate, st.MultiRate)
	}
	if len(st.PerRule) != 2 || st.PerRule[0].Name != "News" || st.PerRule[0].Count != 2 || st.PerRule[0].TopSenders[0].Count != 2 {
		t.Errorf("per rule: %+v", st.PerRule)
	}
	wantActions := []NameCount{{"Archived", 1}, {"Marked as read", 1}, {"Sent to spam", 0}, {"Trashed", 1}}
	if !slices.Equal(st.Actions, wantActions) {
		t.Errorf("actions: %+v", st.Actions)
	}
	wantAccounts := []AccountStat{{"a@x", 2, "50%"}, {"b@x", 2, "50%"}}
	if !slices.Equal(st.PerAccount, wantAccounts) {
		t.Errorf("accounts: %+v", st.PerAccount)
	}
	if !slices.Equal(st.DeadRules, []string{"Idle"}) {
		t.Errorf("dead rules: %v", st.DeadRules)
	}
}

func TestComputeCategorizationStatsEmpty(t *testing.T) {
	st := computeCategorizationStats(nil, nil, nil)
	if st.Emails != 0 || st.MatchRate != "—" || st.MultiRate != "—" {
		t.Errorf("got %+v", st)
	}
}

func TestSenderName(t *testing.T) {
	for from, want := range map[string]string{
		`"Amazon.com" <a@amazon.com>`: "Amazon.com",
		"Etsy <e@etsy.com>":           "Etsy",
		"<bare@x.com>":                "bare@x.com",
		"plain@x.com":                 "plain@x.com",
	} {
		if got := senderName(from); got != want {
			t.Errorf("senderName(%q) = %q, want %q", from, got, want)
		}
	}
}
