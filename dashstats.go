package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sloccy/ollamail-aws/db"
	"github.com/sloccy/ollamail-aws/processor"
)

// Categorization-mix statistics for the dashboard, computed from the history rows of the
// last statsDays days.

const (
	statsDays      = 30
	topSenderCount = 3
)

// NameCount is a named tally.
type NameCount struct {
	Name  string
	Count int
}

// DayVolume is one UTC day's processed emails.
type DayVolume struct {
	Day                time.Time
	Matched, Unmatched int
}

// RuleStat is one rule's matched-email count and the senders it catches most.
type RuleStat struct {
	Name       string
	Count      int
	TopSenders []NameCount
}

// AccountStat is one account's volume and match rate.
type AccountStat struct {
	Email     string
	Emails    int
	MatchRate string
}

// CategorizationStats is everything the dashboard shows about what got labeled.
type CategorizationStats struct {
	Emails     int
	MatchRate  string
	MultiRate  string // share of matched emails that matched more than one rule
	PerDay     []DayVolume
	PerRule    []RuleStat // largest first
	Actions    []NameCount
	PerAccount []AccountStat
	DeadRules  []string // active rules with no matches
}

// emailKey identifies one processed email; the same message ID in two accounts is two
// emails.
type emailKey struct {
	account int64
	message string
}

type emailStat struct {
	first string // earliest row timestamp
	rules map[int64]bool
}

type ruleTally struct {
	name    string
	named   string // timestamp of the row name came from, so a renamed rule shows its newest name
	count   int
	senders map[string]int
}

func percent(n, total int) string {
	if total == 0 {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", 100*float64(n)/float64(total))
}

// sortedCounts returns m's entries, largest first, ties by name.
func sortedCounts(m map[string]int) []NameCount {
	out := make([]NameCount, 0, len(m))
	for name, n := range m {
		out = append(out, NameCount{name, n})
	}
	slices.SortFunc(out, func(a, b NameCount) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Name, b.Name))
	})
	return out
}

// computeCategorizationStats aggregates history rows. A row with no PromptID means the
// email matched nothing; this is deliberately not read from Actions, which manual
// recategorization rewrites.
func computeCategorizationStats(rows []db.HistoryStatRow, activePrompts []db.Prompt, accounts []db.ListAccountsSafeRow, now time.Time) CategorizationStats {
	emails := make(map[emailKey]*emailStat)
	rules := make(map[int64]*ruleTally)
	actions := make(map[string]int)

	for _, r := range rows {
		k := emailKey{r.AccountID, r.MessageID}
		e := emails[k]
		if e == nil {
			e = &emailStat{first: r.Timestamp, rules: make(map[int64]bool)}
			emails[k] = e
		}
		e.first = min(e.first, r.Timestamp)

		for a := range strings.SplitSeq(r.Actions, ", ") {
			switch a {
			case processor.ActionPhraseSpam, processor.ActionPhraseTrash,
				processor.ActionPhraseArchive, processor.ActionPhraseMarkRead:
				actions[a]++
			}
		}

		if r.PromptID == nil {
			continue
		}
		t := rules[*r.PromptID]
		if t == nil {
			t = &ruleTally{senders: make(map[string]int)}
			rules[*r.PromptID] = t
		}
		if r.Timestamp >= t.named {
			t.name, t.named = cmp.Or(r.PromptName, r.LabelName), r.Timestamp
		}
		if !e.rules[*r.PromptID] {
			e.rules[*r.PromptID] = true
			t.count++
			t.senders[r.Sender]++
		}
	}

	st := CategorizationStats{Emails: len(emails), PerDay: make([]DayVolume, statsDays)}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	dayIndex := make(map[string]int, statsDays)
	for i := range st.PerDay {
		day := today.AddDate(0, 0, i-statsDays+1)
		st.PerDay[i].Day = day
		dayIndex[day.Format(time.DateOnly)] = i
	}

	var matched, multi int
	accEmails, accMatched := make(map[int64]int), make(map[int64]int)
	for k, e := range emails {
		i, inWindow := dayIndex[e.first[:min(len(e.first), len(time.DateOnly))]]
		accEmails[k.account]++
		if len(e.rules) == 0 {
			if inWindow {
				st.PerDay[i].Unmatched++
			}
			continue
		}
		matched++
		accMatched[k.account]++
		if len(e.rules) > 1 {
			multi++
		}
		if inWindow {
			st.PerDay[i].Matched++
		}
	}
	st.MatchRate = percent(matched, len(emails))
	st.MultiRate = percent(multi, matched)

	for _, t := range rules {
		senders := sortedCounts(t.senders)
		st.PerRule = append(st.PerRule, RuleStat{Name: t.name, Count: t.count, TopSenders: senders[:min(len(senders), topSenderCount)]})
	}
	slices.SortFunc(st.PerRule, func(a, b RuleStat) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), strings.Compare(a.Name, b.Name))
	})
	st.Actions = []NameCount{
		{"Archived", actions[processor.ActionPhraseArchive]},
		{"Marked as read", actions[processor.ActionPhraseMarkRead]},
		{"Sent to spam", actions[processor.ActionPhraseSpam]},
		{"Trashed", actions[processor.ActionPhraseTrash]},
	}
	for _, a := range accounts {
		st.PerAccount = append(st.PerAccount, AccountStat{a.Email, accEmails[a.ID], percent(accMatched[a.ID], accEmails[a.ID])})
	}
	for _, p := range activePrompts {
		if rules[p.ID] == nil {
			st.DeadRules = append(st.DeadRules, p.Name)
		}
	}
	return st
}
