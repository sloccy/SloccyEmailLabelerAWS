package main

// Renaming the label a rule applies. Gmail keeps a renamed label on its emails, but rules
// and retention settings refer to labels by name, so they have to be moved along with it.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/sloccy/ollamail-aws/db"
	"github.com/sloccy/ollamail-aws/gmail"
)

// renamedLabel returns what name becomes when from is renamed to to, and whether it moves:
// from itself and anything nested under it do.
func renamedLabel(name, from, to string) (string, bool) {
	if name == from {
		return to, true
	}
	if rest, ok := strings.CutPrefix(name, from+"/"); ok {
		return to + "/" + rest, true
	}
	return name, false
}

type labelRenamePlan struct {
	// Refusal says why nothing should be renamed; the rest is empty when set.
	Refusal string
	// Labels holds, per account, the Gmail labels to rename, carrying their new names,
	// parents before children.
	Labels map[int64][]gmail.Label
	// Rules are the other rules that follow, carrying their new label names.
	Rules []db.Prompt
}

// planLabelRename decides what a label rename touches, for the rule ruleID that applies
// to the account scope (nil for all accounts). labels holds the current Gmail labels of the
// accounts in that scope.
func planLabelRename(from, to string, ruleID int64, scope *int64, prompts []db.Prompt, labels map[int64][]gmail.Label) labelRenamePlan {
	refuse := func(why string) labelRenamePlan { return labelRenamePlan{Refusal: why} }
	if strings.HasPrefix(to, from+"/") {
		return refuse("a label can't be moved inside itself")
	}

	plan := labelRenamePlan{Labels: make(map[int64][]gmail.Label)}
	for _, p := range prompts {
		name, moves := renamedLabel(p.LabelName, from, to)
		if p.ID == ruleID || !moves {
			continue
		}
		if scope != nil {
			if p.AccountID == nil {
				return refuse(fmt.Sprintf("the all-accounts rule %q also uses %q", p.Name, p.LabelName))
			}
			if *p.AccountID != *scope {
				continue
			}
		}
		p.LabelName = name
		plan.Rules = append(plan.Rules, p)
	}

	for accountID, existing := range labels {
		// Names that stay put, which a renamed label mustn't collide with. Gmail compares
		// them without regard to case.
		taken := make(map[string]bool)
		var moving []gmail.Label
		for _, l := range existing {
			if name, moves := renamedLabel(l.Name, from, to); moves {
				moving = append(moving, gmail.Label{ID: l.ID, Name: name})
			} else {
				taken[strings.ToLower(l.Name)] = true
			}
		}
		for _, name := range append([]string{to}, labelNames(moving)...) {
			if taken[strings.ToLower(name)] {
				return refuse(fmt.Sprintf("a label named %q already exists", name))
			}
		}
		slices.SortFunc(moving, func(a, b gmail.Label) int { return cmp.Compare(a.Name, b.Name) })
		if len(moving) > 0 {
			plan.Labels[accountID] = moving
		}
	}
	return plan
}

func labelNames(labels []gmail.Label) []string {
	names := make([]string, len(labels))
	for i, l := range labels {
		names[i] = l.Name
	}
	return names
}

type retentionSet struct {
	Rules      []db.LabelRetention
	Exemptions []db.LabelExemption
}

// planRetentionRename works out which retention entries to add and which old ones they
// replace. stored holds the entries under the all-accounts ID and each account in scope.
// A rule for one account leaves all-accounts entries alone, since other accounts still use
// them, and gives its own account a copy under the new name.
func planRetentionRename(from, to string, scope *int64, stored map[int64]retentionSet) (add, remove retentionSet) {
	own := map[string]bool{}
	if scope != nil {
		for _, r := range stored[*scope].Rules {
			own[r.LabelName] = true
		}
	}
	for owner, set := range stored {
		copyOnly := scope != nil && owner == db.AllAccountsID
		if scope != nil && !copyOnly && owner != *scope {
			continue
		}
		target := owner
		if copyOnly {
			target = *scope
		}
		for _, r := range set.Rules {
			name, moves := renamedLabel(r.LabelName, from, to)
			// An account's own age wins over the shared one, so don't copy over it.
			if !moves || (copyOnly && own[r.LabelName]) {
				continue
			}
			add.Rules = append(add.Rules, db.LabelRetention{AccountID: target, LabelName: name, Days: r.Days})
			if !copyOnly {
				remove.Rules = append(remove.Rules, r)
			}
		}
		for _, e := range set.Exemptions {
			name, moves := renamedLabel(e.LabelName, from, to)
			if !moves {
				continue
			}
			add.Exemptions = append(add.Exemptions, db.LabelExemption{AccountID: target, LabelName: name})
			if !copyOnly {
				remove.Exemptions = append(remove.Exemptions, e)
			}
		}
	}
	return add, remove
}

// renameLabel carries a rule's label rename through to Gmail, other rules and retention.
// note says what happened, for the user; err reports anything left undone. Old retention
// entries are only removed once everything else worked, so nothing loses its protection.
func (s *server) renameLabel(ctx context.Context, rule db.Prompt, to string) (note string, err error) {
	from := rule.LabelName
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	accounts, err := s.store.ListAccounts(ctx)
	if err != nil {
		return "", fmt.Errorf("list accounts: %w", err)
	}
	prompts, err := s.store.ListPrompts(ctx)
	if err != nil {
		return "", fmt.Errorf("list rules: %w", err)
	}

	var failed []string
	fail := func(what string, err error) {
		slog.Error("rename label", "from", from, "to", to, "step", what, "err", err)
		failed = append(failed, what)
	}
	services := make(map[int64]*gmail.Client)
	emails := make(map[int64]string)
	labels := make(map[int64][]gmail.Label)
	scopes := []int64{db.AllAccountsID}
	for _, account := range accounts {
		if rule.AccountID != nil && *rule.AccountID != account.ID {
			continue
		}
		scopes = append(scopes, account.ID)
		emails[account.ID] = account.Email
		svc, err := s.gmailServiceFor(ctx, account)
		if err == nil {
			labels[account.ID], err = gmail.ListLabels(ctx, svc)
		}
		if err != nil {
			fail(account.Email, err)
			continue
		}
		services[account.ID] = svc
	}

	plan := planLabelRename(from, to, rule.ID, rule.AccountID, prompts, labels)
	if plan.Refusal != "" {
		return "label not renamed: " + plan.Refusal, nil
	}

	for accountID, moving := range plan.Labels {
		for _, l := range moving {
			if err := gmail.RenameLabel(ctx, services[accountID], l.ID, l.Name); err != nil {
				fail(emails[accountID], err)
				break
			}
		}
	}

	for _, p := range plan.Rules {
		params := db.UpdatePromptParams{
			ID: p.ID, Name: p.Name, Instructions: p.Instructions, LabelName: p.LabelName,
			ActionArchive: p.ActionArchive, ActionSpam: p.ActionSpam, ActionTrash: p.ActionTrash,
			ActionMarkRead: p.ActionMarkRead, StopProcessing: p.StopProcessing,
		}
		if p.AccountID != nil {
			params.AccountID = sql.NullInt64{Int64: *p.AccountID, Valid: true}
		}
		if err := s.store.UpdatePrompt(ctx, params); err != nil {
			fail("rule "+p.Name, err)
		}
	}

	stored := make(map[int64]retentionSet, len(scopes))
	for _, scope := range scopes {
		var set retentionSet
		var rulesErr, exemptErr error
		set.Rules, rulesErr = s.store.GetLabelRetention(ctx, scope)
		set.Exemptions, exemptErr = s.store.GetLabelExemptions(ctx, scope)
		if err := cmp.Or(rulesErr, exemptErr); err != nil {
			fail("retention settings", err)
		}
		stored[scope] = set
	}
	add, remove := planRetentionRename(from, to, rule.AccountID, stored)
	for _, r := range add.Rules {
		if err := s.store.AddLabelRetention(ctx, db.AddLabelRetentionParams{AccountID: r.AccountID, LabelName: r.LabelName, Days: r.Days}); err != nil {
			fail("retention rule for "+r.LabelName, err)
		}
	}
	for _, e := range add.Exemptions {
		if err := s.store.AddLabelExemption(ctx, db.AddLabelExemptionParams{AccountID: e.AccountID, LabelName: e.LabelName}); err != nil {
			fail("Never Delete for "+e.LabelName, err)
		}
	}
	if len(failed) > 0 {
		return "", fmt.Errorf("label rename incomplete (%s); old retention settings were kept", strings.Join(failed, ", "))
	}
	for _, r := range remove.Rules {
		if err := s.store.DeleteLabelRetention(ctx, db.DeleteLabelRetentionParams{ID: r.ID, AccountID: r.AccountID}); err != nil {
			fail("old retention rule", err)
		}
	}
	for _, e := range remove.Exemptions {
		if err := s.store.DeleteLabelExemption(ctx, db.DeleteLabelExemptionParams{ID: e.ID, AccountID: e.AccountID}); err != nil {
			fail("old Never Delete entry", err)
		}
	}
	if len(failed) > 0 {
		return "", errors.New("label renamed, but some old retention settings remain")
	}
	return "label renamed", nil
}
