package retention

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"

	"github.com/sloccy/ollamail-aws/db"
	gmailpkg "github.com/sloccy/ollamail-aws/gmail"
)

const maxRetentionIDs = 2500
const maxPages = 5

// maxRetentionDays caps a rule's day count at 100 years — far beyond any real mailbox.
const maxRetentionDays = 36500

// clampDays bounds a stored retention day-count to [1, maxRetentionDays] before the
// int64->int conversion. The write path validates days > 0, but rows also arrive via
// config import, and DynamoDB stores int64: an unchecked conversion truncates on 32-bit
// platforms (CodeQL go/incorrect-integer-conversion), and a negative value would make
// FetchEmailsOlderThan's before: date land in the future — a query matching every email.
func clampDays(d int64) int {
	if d < 1 {
		return 1
	}
	if d > maxRetentionDays {
		return maxRetentionDays
	}
	return int(d)
}

// Cleanup trashes emails that exceed retention rules for the given account.
func Cleanup(ctx context.Context, store db.StoreIface, svc *gmailpkg.Client, accountID int64) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("retention panic", "account_id", accountID, "err", r, "stack", string(debug.Stack()))
		}
	}()

	if err := cleanup(ctx, store, svc, accountID); err != nil {
		slog.Error("retention error", "account_id", accountID, "err", err)
	}
}

// Settings is one scope's retention configuration: an account's own, or the all-accounts one.
type Settings struct {
	Days       int64 // delete everything older than this; 0 means off
	LabelRules []db.LabelRetention
	Exemptions []db.LabelExemption
}

// Load reads the retention settings stored under accountID.
func Load(ctx context.Context, store db.StoreIface, accountID int64) (Settings, error) {
	var s Settings
	var err error
	if s.LabelRules, err = store.GetLabelRetention(ctx, accountID); err != nil {
		return Settings{}, err
	}
	if s.Exemptions, err = store.GetLabelExemptions(ctx, accountID); err != nil {
		return Settings{}, err
	}
	global, err := store.GetAccountRetention(ctx, accountID)
	if errors.Is(err, db.ErrNotFound) {
		return s, nil
	}
	if err != nil {
		// A real lookup failure. Swallowing it would silently skip the delete-older-than
		// rule on any DynamoDB throttle or outage; Cleanup logs what we return.
		return Settings{}, fmt.Errorf("get account retention: %w", err)
	}
	if global.GlobalDays.Valid {
		s.Days = global.GlobalDays.Int64
	}
	return s, nil
}

// merge layers an account's own settings over the all-accounts ones: label rules and
// exemptions are combined, and where both set the same label's age or the delete-older-than
// age, the account's value wins.
func merge(shared, own Settings) Settings {
	out := Settings{
		Days:       cmp.Or(own.Days, shared.Days),
		LabelRules: slices.Clone(own.LabelRules),
		Exemptions: slices.Concat(own.Exemptions, shared.Exemptions),
	}
	for _, rule := range shared.LabelRules {
		if !slices.ContainsFunc(own.LabelRules, func(r db.LabelRetention) bool { return r.LabelName == rule.LabelName }) {
			out.LabelRules = append(out.LabelRules, rule)
		}
	}
	return out
}

func cleanup(ctx context.Context, store db.StoreIface, svc *gmailpkg.Client, accountID int64) error {
	shared, err := Load(ctx, store, db.AllAccountsID)
	if err != nil {
		return err
	}
	own, err := Load(ctx, store, accountID)
	if err != nil {
		return err
	}
	settings := merge(shared, own)
	labelRules, exemptions := settings.LabelRules, settings.Exemptions
	exemptSet := make(map[string]bool, len(exemptions))
	for _, e := range exemptions {
		exemptSet[e.LabelName] = true
	}

	trashed := make(map[string]bool)

	// Per-label retention rules
	for _, rule := range labelRules {
		if exemptSet[rule.LabelName] {
			continue
		}
		trashOlderThan(ctx, svc, trashed, "label "+rule.LabelName, func() ([]string, error) {
			return gmailpkg.FetchEmailsOlderThan(ctx, svc, clampDays(rule.Days), rule.LabelName, nil, maxPages)
		})
	}

	// Delete-older-than rule
	if settings.Days <= 0 {
		return nil
	}

	// Build exclusion list: labels with specific rules + exemptions
	var excludeLabels []string
	for _, rule := range labelRules {
		excludeLabels = append(excludeLabels, rule.LabelName)
	}
	for _, e := range exemptions {
		excludeLabels = append(excludeLabels, e.LabelName)
	}

	trashOlderThan(ctx, svc, trashed, "global", func() ([]string, error) {
		return gmailpkg.FetchEmailsOlderThan(ctx, svc, clampDays(settings.Days), "", excludeLabels, maxPages)
	})
	return nil
}

// trashOlderThan pages through fetch (a FetchEmailsOlderThan call bound to one label rule
// or the global rule) and trashes newly-seen ids, deduping against trashed (shared across
// both the per-label and global loops in cleanup, since a message can match more than one
// rule). Stops once maxRetentionIDs total ids have been trashed this run, fetch errors, a
// page yields nothing new, or fetch returns fewer than a full page (no more pages).
// logLabel identifies the rule in error/log output.
func trashOlderThan(ctx context.Context, svc *gmailpkg.Client, trashed map[string]bool, logLabel string, fetch func() ([]string, error)) {
	for len(trashed) < maxRetentionIDs {
		ids, err := fetch()
		if err != nil {
			slog.Error("fetch older emails", "rule", logLabel, "err", err)
			return
		}
		var toTrash []string
		for _, id := range ids {
			if !trashed[id] {
				toTrash = append(toTrash, id)
				trashed[id] = true
			}
		}
		if len(toTrash) == 0 {
			return
		}
		if err := gmailpkg.BatchTrashEmails(ctx, svc, toTrash); err != nil {
			slog.Error("trash emails", "rule", logLabel, "err", err)
		}
		if len(ids) < gmailpkg.PageSize {
			return // no more pages
		}
	}
}
