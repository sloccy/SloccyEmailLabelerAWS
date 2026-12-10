package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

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

// RuleStat is one rule's matched-email count and the senders it catches most.
type RuleStat struct {
	Name       string
	Count      int
	TopSenders []SenderCount
}

// SenderCount is one sender's tally under a rule.
type SenderCount struct {
	Name  string // display name, or the address when there is none
	Full  string // the From header as received
	Count int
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
	MultiRate  string     // share of matched emails that matched more than one rule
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

// senderName shortens a From header ("Name <addr>") to the name, or the bare address.
func senderName(from string) string {
	name, addr, _ := strings.Cut(from, "<")
	return cmp.Or(strings.Trim(name, `" `), strings.TrimSuffix(strings.TrimSpace(addr), ">"))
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
func computeCategorizationStats(rows []db.HistoryStatRow, activePrompts []db.Prompt, accounts []db.ListAccountsSafeRow) CategorizationStats {
	emails := make(map[emailKey]map[int64]bool) // the rules each email matched
	rules := make(map[int64]*ruleTally)
	actions := make(map[string]int)

	for _, r := range rows {
		k := emailKey{r.AccountID, r.MessageID}
		matchedRules := emails[k]
		if matchedRules == nil {
			matchedRules = make(map[int64]bool)
			emails[k] = matchedRules
		}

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
		if !matchedRules[*r.PromptID] {
			matchedRules[*r.PromptID] = true
			t.count++
			t.senders[r.Sender]++
		}
	}

	st := CategorizationStats{Emails: len(emails)}

	var matched, multi int
	accEmails, accMatched := make(map[int64]int), make(map[int64]int)
	for k, matchedRules := range emails {
		accEmails[k.account]++
		if len(matchedRules) == 0 {
			continue
		}
		matched++
		accMatched[k.account]++
		if len(matchedRules) > 1 {
			multi++
		}
	}
	st.MatchRate = percent(matched, len(emails))
	st.MultiRate = percent(multi, matched)

	for _, t := range rules {
		rule := RuleStat{Name: t.name, Count: t.count}
		senders := sortedCounts(t.senders)
		for _, s := range senders[:min(len(senders), topSenderCount)] {
			rule.TopSenders = append(rule.TopSenders, SenderCount{senderName(s.Name), s.Name, s.Count})
		}
		st.PerRule = append(st.PerRule, rule)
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
