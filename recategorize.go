package main

import (
	"cmp"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sloccy/ollamail-aws/db"
	"github.com/sloccy/ollamail-aws/gmail"
	"github.com/sloccy/ollamail-aws/processor"
)

// ============================================================
// Recategorize
// ============================================================

// parseIDList parses a repeated form field of decimal int64 ids, skipping any value that
// doesn't parse rather than failing the whole request over one bad value. Shared by the
// single-email and bulk recategorize handlers.
func parseIDList(values []string) []int64 {
	var out []int64
	for _, v := range values {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			out = append(out, id)
		}
	}
	return out
}

func idSet(ids []int64) map[int64]bool {
	set := make(map[int64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// joinIDs renders ids as a comma-separated decimal string, for the CSV-encoded prompt-id
// columns (AddedPrompts/RemovedPrompts/CurrentPromptIds) db.InsertEmailCorrectionParams
// expects. Returns "" for an empty/nil slice.
func joinIDs(ids []int64) string {
	if len(ids) == 0 {
		return ""
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

type recategorizeFormData struct {
	HistoryID int64
	MessageID string
	AccountID int64
	Subject   string
	Sender    string
	Prompts   []promptCheckbox
}

type promptCheckbox struct {
	Prompt  db.Prompt
	Checked bool
}

// exampleVerdict is one rule's outcome for one reviewed email: which of the two buckets it
// belongs in, and whether the user actually changed this rule's checkbox (a real correction)
// versus left it as it was (a plain confirmation). See db.PromptExample.Missed.
type exampleVerdict struct {
	Verdict string
	Missed  bool
}

// singleRecategorizeVerdicts computes, for a single-email recategorization, an
// exampleVerdict for every active prompt on the account that the post-correction state
// actually has an opinion on. This mirrors the full checkbox state the user actually saw in
// recategorize_form.html: a rule now checked is real signal (confirmed_positive, whether it
// was already checked or the user just added it), and a rule the user just *unchecked* is
// real signal too (confirmed_negative — a genuine "this was wrong" correction). A rule left
// unchecked before and after gets nothing: recording every untouched rule as a negative on
// every reviewed email would flood each rule's negative list with noise nobody actually
// confirmed, just because the rule happened not to be involved in this particular review —
// see db.VerdictConfirmedNegative's doc comment. Compare bulkVerdictsAndPlan, whose table
// only covers rules the user explicitly pointed at, because a bulk "apply to all" / "remove
// from all" action isn't a per-email review and doesn't put every rule in front of the user
// the way this form does.
func singleRecategorizeVerdicts(allPromptIDs []int64, currentIDs, requestedIDs map[int64]bool) map[int64]exampleVerdict {
	verdicts := make(map[int64]exampleVerdict, len(allPromptIDs))
	for _, pid := range allPromptIDs {
		was, is := currentIDs[pid], requestedIDs[pid]
		if !was && !is {
			continue // still doesn't match; nothing was confirmed or corrected here
		}
		v := exampleVerdict{Missed: was != is}
		if is {
			v.Verdict = db.VerdictConfirmedPositive
		} else {
			v.Verdict = db.VerdictConfirmedNegative
		}
		verdicts[pid] = v
	}
	return verdicts
}

// exampleTriggerKind maps one example's (Verdict, Missed) pair to the TriggerKind* value
// IncrementVersionObservedBy expects, or "" for a plain affirmation (Missed == false) —
// there's nothing to attribute to the version ledger when the rule already had it right.
// A rule that should have matched and didn't (confirmed_positive, missed) is a false
// negative; a rule that shouldn't have matched but did (confirmed_negative, missed) is a
// false positive.
func exampleTriggerKind(ex db.PromptExample) string {
	if !ex.Missed {
		return ""
	}
	if ex.Verdict == db.VerdictConfirmedPositive {
		return db.TriggerKindFalseNegative
	}
	return db.TriggerKindFalsePositive
}

// incrementVersionObservedFor updates each Missed example's PromptVersion with what it
// actually turned out to be — one more piece of production evidence against whatever rule
// text was live when the mismatched email came in (see db.PromptVersion.ObservedFP/
// ObservedFN). Plain affirmations (Missed == false) are skipped via exampleTriggerKind
// returning "", not filtered here, so this can just iterate every example unconditionally.
//
// Examples sharing the same (promptID, versionID, kind) — routine from the bulk
// recategorize path, where the same rule version is touched by many messages in one action
// — are aggregated into a single ADD update for their combined count, rather than one
// UpdateItem per example; a 50-email bulk action touching a handful of rules costs a
// handful of writes here instead of up to 50. Best-effort and fire-and-forget by design
// (matches IncrementVersionObservedBy's own doc comment) — bookkeeping for a future improve
// round must never be able to slow down or fail a correction the user is actively waiting on.
func incrementVersionObservedFor(ctx context.Context, store versionObserver, examples []db.PromptExample, superseded ...db.PromptExample) {
	type versionKind struct {
		promptID, versionID int64
		kind                string
	}
	counts := make(map[versionKind]int64, len(examples))
	add := func(rows []db.PromptExample, n int64) {
		for _, ex := range rows {
			if kind := exampleTriggerKind(ex); kind != "" {
				counts[versionKind{ex.PromptID, ex.PromptVersionID, kind}] += n
			}
		}
	}
	add(examples, 1)
	add(superseded, -1)
	for k, n := range counts {
		if n == 0 {
			continue
		}
		store.IncrementVersionObservedBy(ctx, k.promptID, k.versionID, k.kind, n)
	}
}

// versionObserver is the one method incrementVersionObservedFor needs — declared locally
// so a test can supply a trivial fake without pulling in the rest of db.Store's surface.
type versionObserver interface {
	IncrementVersionObservedBy(ctx context.Context, promptID, versionID int64, kind string, n int64)
}

// supersede folds one review of an email into the examples earlier reviews of that same
// email left behind. A later review replaces an earlier one, and Missed is always measured
// against what the model originally said, not against the state a previous correction left:
// changing your mind back must read as "the rule had it right", not as a second mistake.
// The original verdict is recoverable from the oldest example, since Missed records whether
// the model disagreed with it.
//
// base carries the email's details for the rows written; verdicts is what this review says
// on its own; final is which rules match once it's applied; prior is every stored example
// for this email. It returns the rows to write, the rows they replace, and the rules whose
// final state agrees with the model.
func supersede(base db.PromptExample, verdicts map[int64]exampleVerdict, final map[int64]bool, prior []db.PromptExample, promptByID map[int64]db.Prompt) (write, remove []db.PromptExample, agreed map[int64]bool) {
	agreed = make(map[int64]bool)
	byPrompt := make(map[int64][]db.PromptExample)
	for _, ex := range prior {
		byPrompt[ex.PromptID] = append(byPrompt[ex.PromptID], ex)
	}
	row := func(pid int64, verdict string, missed bool, versionID int64) db.PromptExample {
		ex := base
		ex.PromptID, ex.Verdict, ex.Missed, ex.PromptVersionID = pid, verdict, missed, versionID
		return ex
	}

	for pid, v := range verdicts {
		if len(byPrompt[pid]) == 0 {
			write = append(write, row(pid, v.Verdict, v.Missed, promptByID[pid].CurrentVersionID))
			agreed[pid] = !v.Missed
		}
	}

	for pid, rows := range byPrompt {
		slices.SortFunc(rows, func(a, b db.PromptExample) int { return cmp.Compare(a.ID, b.ID) })
		oldest, newest := rows[0], rows[len(rows)-1]
		original := (oldest.Verdict == db.VerdictConfirmedPositive) != oldest.Missed
		want := final[pid]
		verdict := db.VerdictConfirmedNegative
		if want {
			verdict = db.VerdictConfirmedPositive
		}
		missed := want != original
		agreed[pid] = !missed

		_, reviewed := verdicts[pid]
		if !reviewed && len(rows) == 1 && newest.Verdict == verdict && newest.Missed == missed {
			continue // already says the right thing
		}
		// A resolved row with this verdict has already been built into the rule; writing a
		// fresh one would look like the problem had come back.
		resolved := false
		for _, ex := range rows {
			if ex.ResolvedBySuggestionID != nil && ex.Verdict == verdict {
				resolved = true
				continue
			}
			remove = append(remove, ex)
		}
		if resolved || (!want && !original) {
			continue
		}
		ex := row(pid, verdict, missed, oldest.PromptVersionID)
		ex.Sender = cmp.Or(ex.Sender, newest.Sender)
		ex.Subject = cmp.Or(ex.Subject, newest.Subject)
		ex.BodyExcerpt = cmp.Or(ex.BodyExcerpt, newest.BodyExcerpt)
		ex.Note = cmp.Or(ex.Note, newest.Note)
		write = append(write, ex)
	}
	return write, remove, agreed
}

// messageReview is one email's review as recordReviews takes it — see supersede for what
// the fields mean.
type messageReview struct {
	base     db.PromptExample
	verdicts map[int64]exampleVerdict
	final    map[int64]bool
}

// priorExamples returns the stored examples for one account's messages, keyed by message ID.
// A failed read is logged and treated as no history.
func (s *server) priorExamples(ctx context.Context, accountID int64, prompts []db.Prompt, messageIDs []string) map[string][]db.PromptExample {
	ids := make([]int64, len(prompts))
	for i, p := range prompts {
		ids[i] = p.ID
	}
	prior, err := s.store.ListExamplesForMessages(ctx, ids, accountID, messageIDs)
	if err != nil {
		slog.Error("review: read earlier examples", "account_id", accountID, "err", err)
	}
	return prior
}

// recordReviews stores the examples for a set of reviewed emails, replacing what earlier
// reviews of them recorded, and keeps the version counters and improve queue in step. Every
// review path (recategorize and confirm, single and bulk) goes through here. It returns the
// rules that agreed with the model on at least one email and those that missed on at least
// one.
func (s *server) recordReviews(ctx context.Context, promptByID map[int64]db.Prompt, reviews []messageReview, prior map[string][]db.PromptExample) (agreed, missed map[int64]bool) {
	agreed, missed = map[int64]bool{}, map[int64]bool{}
	var write, remove []db.PromptExample
	for _, r := range reviews {
		w, rm, ok := supersede(r.base, r.verdicts, r.final, prior[r.base.MessageID], promptByID)
		write = append(write, w...)
		remove = append(remove, rm...)
		for pid, good := range ok {
			if good {
				agreed[pid] = true
			} else {
				missed[pid] = true
			}
		}
	}

	// Insert before deleting, so a failure can't lose the record altogether.
	if err := s.store.InsertPromptExamples(ctx, write); err != nil {
		slog.Error("review: insert prompt examples", "err", err)
		return agreed, missed
	}
	if err := s.store.DeletePromptExamples(ctx, remove); err != nil {
		slog.Error("review: delete superseded examples", "err", err)
	}
	s.settleExampleChange(ctx, write, remove, nil)
	return agreed, missed
}

// settleExampleChange brings the version counters and improve queue into step after the
// rows in remove have been replaced by those in write. kept are rows for the same emails
// that were already there and stay: they aren't counted again, but a correction one of
// them still records isn't withdrawn.
func (s *server) settleExampleChange(ctx context.Context, write, remove, kept []db.PromptExample) {
	incrementVersionObservedFor(ctx, s.store, write, remove...)

	// A correction that has been taken back no longer calls for improving the rule.
	type ruleEmail struct {
		promptID  int64
		messageID string
	}
	stillMissed := make(map[ruleEmail]bool)
	key := func(ex db.PromptExample) ruleEmail { return ruleEmail{ex.PromptID, ex.MessageID} }
	for _, ex := range slices.Concat(write, kept) {
		if ex.Missed {
			stillMissed[key(ex)] = true
		}
	}
	for _, ex := range remove {
		if ex.Missed && !stillMissed[key(ex)] {
			stillMissed[key(ex)] = true // handled; don't repeat
			if err := s.store.RemoveFromImproveQueue(ctx, ex.PromptID, ex.MessageID); err != nil {
				slog.Error("review: remove from improve queue", "prompt_id", ex.PromptID, "err", err)
			}
		}
	}
}

// collapseDuplicates reduces one rule's rows to one per email, for data written before a
// later review replaced an earlier one. The newest row's verdict stands; whether the rule
// got it wrong is worked out from the oldest, which records what the model first said (see
// supersede). keep is the surviving rows, of which rewritten need saving again; replaced is
// every stored row that goes away or is overwritten.
func collapseDuplicates(rows []db.PromptExample) (keep, rewritten, replaced []db.PromptExample) {
	keep, older := newestPerMessage(rows)
	oldest := make(map[string]db.PromptExample, len(older))
	for _, ex := range older {
		if cur, ok := oldest[ex.MessageID]; !ok || ex.ID < cur.ID {
			oldest[ex.MessageID] = ex
		}
	}
	replaced = older
	for i, ex := range keep {
		first, ok := oldest[ex.MessageID]
		if !ok {
			continue
		}
		original := (first.Verdict == db.VerdictConfirmedPositive) != first.Missed
		missed := (ex.Verdict == db.VerdictConfirmedPositive) != original
		if missed == ex.Missed {
			continue
		}
		replaced = append(replaced, ex)
		keep[i].Missed, keep[i].PromptVersionID = missed, first.PromptVersionID
		rewritten = append(rewritten, keep[i])
	}
	return keep, rewritten, replaced
}

// otherRows drops from replaced the rows that were overwritten in place rather than
// deleted: those whose key a rewritten row now holds.
func otherRows(replaced, rewritten []db.PromptExample) []db.PromptExample {
	over := make(map[int64]bool, len(rewritten))
	for _, ex := range rewritten {
		over[ex.ID] = true
	}
	return slices.DeleteFunc(slices.Clone(replaced), func(ex db.PromptExample) bool { return over[ex.ID] })
}

// editExample returns ex with one of its two facts flipped, for the examples pop-up.
// "verdict" changes whether the rule should match: what the model originally said stays, so
// whether it was wrong flips too. "missed" corrects the record of what the model said.
func editExample(ex db.PromptExample, field string) (db.PromptExample, bool) {
	switch field {
	case "verdict":
		if ex.Verdict == db.VerdictConfirmedPositive {
			ex.Verdict = db.VerdictConfirmedNegative
		} else {
			ex.Verdict = db.VerdictConfirmedPositive
		}
		ex.Missed = !ex.Missed
	case "missed":
		ex.Missed = !ex.Missed
	default:
		return ex, false
	}
	// Whatever a suggestion fixed no longer describes this row.
	ex.ResolvedBySuggestionID = nil
	return ex, true
}

func (s *server) handleRecategorizeForm(w http.ResponseWriter, r *http.Request) {
	id, ok := requireID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := s.store.GetHistoryRow(ctx, id)
	if err != nil {
		http.Error(w, "history row not found", http.StatusNotFound)
		return
	}

	currentIDs, err := s.store.GetCurrentPromptIDsForMessage(ctx, row.AccountID, row.MessageID)
	if err != nil {
		currentIDs = map[int64]bool{}
	}

	prompts, _ := s.store.ListActivePromptsForAccount(ctx, row.AccountID)

	checkboxes := make([]promptCheckbox, len(prompts))
	for i, p := range prompts {
		checkboxes[i] = promptCheckbox{Prompt: p, Checked: currentIDs[p.ID]}
	}

	data := recategorizeFormData{
		HistoryID: id,
		MessageID: row.MessageID,
		AccountID: row.AccountID,
		Subject:   row.Subject,
		Sender:    row.Sender,
		Prompts:   checkboxes,
	}
	s.fragmentResponse(w, "recategorize_form.html", data, "")
}

func (s *server) handleRecategorize(w http.ResponseWriter, r *http.Request) {
	id, ok := requireID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	row, err := s.store.GetHistoryRow(ctx, id)
	if err != nil {
		http.Error(w, "history row not found", http.StatusNotFound)
		return
	}

	requestedList := parseIDList(r.Form["prompt_ids"])
	requested := idSet(requestedList)
	improveSet := idSet(parseIDList(r.Form["improve_prompt_ids"]))

	note := r.FormValue("note")

	// Current applied prompts
	currentIDs, _ := s.store.GetCurrentPromptIDsForMessage(ctx, row.AccountID, row.MessageID)

	// Load all prompts for this account (to get labels + actions)
	allPrompts, _ := s.store.ListActivePromptsForAccount(ctx, row.AccountID)
	promptByID := make(map[int64]db.Prompt, len(allPrompts))
	allPromptIDs := make([]int64, len(allPrompts))
	for i, p := range allPrompts {
		promptByID[p.ID] = p
		allPromptIDs[i] = p.ID
	}

	// Compute diffs. keptIDs (prompts requested and already current) is derived here
	// alongside removedIDs rather than in a second pass over newCurrentIDs below: since
	// requested is exactly the post-correction current set (see requestedList's use as
	// CurrentPromptIds further down), keptIDs = currentIDs ∩ requested and removedIDs =
	// currentIDs \ requested fall out of one loop.
	var addedIDs, removedIDs, keptIDs []int64
	for pid := range requested {
		if !currentIDs[pid] {
			addedIDs = append(addedIDs, pid)
		}
	}
	for pid := range currentIDs {
		if requested[pid] {
			keptIDs = append(keptIDs, pid)
		} else {
			removedIDs = append(removedIDs, pid)
		}
	}

	// Apply Gmail changes if we have an account
	account, gmailErr := s.store.GetAccount(ctx, row.AccountID)
	var svc *gmail.Client
	if gmailErr == nil && row.AccountID != 0 {
		svc, _ = s.gmailServiceFor(ctx, account)
	}

	s.applyRecategorizeToGmail(ctx, svc, []string{row.MessageID}, promptByID, addedIDs, removedIDs)

	// Record a permanent example for every rule this email now matches, or that the user
	// just unmatched it from — see singleRecategorizeVerdicts for the exact table. This is
	// the corpus AI prompt improvement now draws from (selectExamplesForImprove,
	// improve.go), instead of seeing only whatever single email triggered the current round.
	verdicts := singleRecategorizeVerdicts(allPromptIDs, currentIDs, requested)
	prior := s.priorExamples(ctx, row.AccountID, allPrompts, []string{row.MessageID})
	var msg gmail.Message
	haveMsg := false
	if svc != nil && len(verdicts) > 0 {
		// Fetched once at the larger 4000-char size (matching the existing suggestion
		// snapshot) and reused only for the example excerpt (further truncated below) — the
		// improve queue write below has no Gmail dependency at all (see enqueueImproveFlags),
		// so a failed fetch no longer blocks flagging a rule for improvement the way it did
		// when seedImproveSuggestions needed EmailBodySnapshot from this same call.
		if m, err := gmail.FetchMessage(ctx, svc, row.MessageID, 0); err == nil {
			msg = m
			haveMsg = true
		} else {
			slog.Error("recategorize: fetch message for examples", "err", err)
		}
	}
	if (len(verdicts) > 0 && haveMsg) || len(prior[row.MessageID]) > 0 {
		base := db.PromptExample{
			AccountID: row.AccountID, MessageID: row.MessageID, Note: note,
			Sender: cmp.Or(msg.Sender, row.Sender), Subject: cmp.Or(msg.Subject, row.Subject),
			BodyExcerpt: gmail.CollapseExcerpt(msg.Body, db.ExampleExcerptRunes),
		}
		agreed, _ := s.recordReviews(ctx, promptByID, []messageReview{{base, verdicts, requested}}, prior)
		// Nothing to improve where the model turned out to be right.
		for pid := range agreed {
			delete(improveSet, pid)
		}
	}

	// Rewrite history so it mirrors the post-correction labeling state
	var addedPrompts []db.Prompt
	for _, pid := range addedIDs {
		if p, ok := promptByID[pid]; ok {
			addedPrompts = append(addedPrompts, p)
		}
	}
	// RewriteHistoryForMessages, not a dedicated single-message method — one-element plan
	// slice, same batched delete+put path the bulk recategorize handler uses.
	_ = s.store.RewriteHistoryForMessages(ctx, row.AccountID, row.AccountEmail, []db.RewriteMessagePlan{{
		MessageID: row.MessageID, Subject: row.Subject, Sender: row.Sender,
		KeptIDs: keptIDs, AddedPrompts: addedPrompts,
	}})

	if _, err := s.store.InsertEmailCorrection(ctx, db.InsertEmailCorrectionParams{
		AccountID:        row.AccountID,
		MessageID:        row.MessageID,
		AddedPrompts:     joinIDs(addedIDs),
		RemovedPrompts:   joinIDs(removedIDs),
		CurrentPromptIds: joinIDs(requestedList),
		Note:             note,
	}); err != nil {
		slog.Error("recategorize: insert email correction", "err", err)
	}

	// Queue flagged rules for improvement instead of starting a round now — see
	// db.ImproveQueueEntry's doc comment. Nothing calls the improve worker until the user
	// presses Start on the Prompt Updates page (handleImproveQueueStart/StartAll, server.go).
	s.enqueueImproveFlags(ctx, improveSet, addedIDs, row.MessageID, row.Sender, row.Subject, note)

	setHxTrigger(w, map[string]any{
		triggerShowToast:              map[string]any{toastKeyMessage: "Recategorization applied", jsonKeyType: toastTypeSuccess},
		"closeModal":                  "recategorize-modal",
		triggerRefreshSuggestionBadge: "1",
		"refreshHistory":              "1",
		triggerRefreshSuggestions:     "1",
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

// handleConfirmCategorization is the "the labeling is already right" counterpart to
// handleRecategorize: it records the message's current prompt-match state as a confirmed
// example for every active rule on the account, without touching Gmail, history, or
// suggestions. This is how a user builds up the improve corpus for emails that were
// already labeled correctly — recategorizing them would be a no-op diff that (before this
// handler existed) recorded nothing at all.
func (s *server) handleConfirmCategorization(w http.ResponseWriter, r *http.Request) {
	id, ok := requireID(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := s.store.GetHistoryRow(ctx, id)
	if err != nil {
		http.Error(w, "history row not found", http.StatusNotFound)
		return
	}
	s.confirmCategorization(ctx, row.AccountID, row.MessageID, row.Sender, row.Subject)
	setHxTrigger(w, map[string]any{
		triggerShowToast: map[string]any{toastKeyMessage: "Categorization confirmed", jsonKeyType: toastTypeSuccess},
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

// confirmCategorization records accountID/messageID's current prompt-match state as a
// confirmed_positive example for every currently-applied prompt — nothing is written for
// the account's other active rules, since "this rule wasn't involved" isn't a confirmed
// negative (see db.VerdictConfirmedNegative's doc comment on why that would just be noise on
// every rule's negative list). Since currentIDs is passed as both the "before" and "after"
// state, singleRecategorizeVerdicts' Missed computation is always false here, matching
// "nothing was actually corrected." Shared by the single (see handleConfirmCategorization
// above) and bulk (recategorize_bulk.go) confirm handlers. Unlike handleRecategorize, a
// failed message fetch doesn't cancel the write — sender/subject from the history row are
// still useful signal even with an empty body excerpt, matching the bulk recategorize
// path's own tolerance for a missing excerpt (see fetchExcerptsBounded, recategorize_bulk.go).
func (s *server) confirmCategorization(ctx context.Context, accountID int64, messageID, fallbackSender, fallbackSubject string) {
	currentIDs, err := s.store.GetCurrentPromptIDsForMessage(ctx, accountID, messageID)
	if err != nil {
		currentIDs = map[int64]bool{}
	}
	allPrompts, _ := s.store.ListActivePromptsForAccount(ctx, accountID)
	if len(allPrompts) == 0 {
		return
	}
	promptByID := make(map[int64]db.Prompt, len(allPrompts))
	allPromptIDs := make([]int64, len(allPrompts))
	for i, p := range allPrompts {
		promptByID[p.ID] = p
		allPromptIDs[i] = p.ID
	}
	verdicts := singleRecategorizeVerdicts(allPromptIDs, currentIDs, currentIDs)

	sender, subject, excerpt := fallbackSender, fallbackSubject, ""
	account, gmailErr := s.store.GetAccount(ctx, accountID)
	if gmailErr == nil && accountID != 0 {
		if svc, err := s.gmailServiceFor(ctx, account); err == nil {
			if m, err := gmail.FetchMessage(ctx, svc, messageID, 0); err == nil {
				if m.Sender != "" {
					sender = m.Sender
				}
				if m.Subject != "" {
					subject = m.Subject
				}
				excerpt = gmail.CollapseExcerpt(m.Body, db.ExampleExcerptRunes)
			} else {
				slog.Error("confirm categorization: fetch message for examples", "err", err)
			}
		}
	}

	base := db.PromptExample{
		AccountID: accountID, MessageID: messageID, Sender: sender, Subject: subject, BodyExcerpt: excerpt,
	}
	s.recordReviews(ctx, promptByID, []messageReview{{base, verdicts, currentIDs}},
		s.priorExamples(ctx, accountID, allPrompts, []string{messageID}))
}

// applyRecategorizeToGmail pushes an add/remove prompt diff to Gmail for messageIDs: it
// builds a label cache for any newly-needed labels, applies the added prompts' label/action
// changes (via processor.ModifyForPrompt), and reverses the removed prompts' changes (via
// processor.ReverseModifyForPrompt, including restoring INBOX for any message untrashed by a
// removed prompt). No-op if svc is nil or there's nothing to apply. Shared by the
// single-email path (recategorize.go, one-element messageIDs) and the bulk path
// (recategorize_bulk.go, one call per account covering every selected message in it) — Gmail's
// batchModify add/remove is idempotent, so applying the same diff across multiple messages at
// once is safe.
func (s *server) applyRecategorizeToGmail(ctx context.Context, svc *gmail.Client, messageIDs []string, promptByID map[int64]db.Prompt, addedIDs, removedIDs []int64) {
	if svc == nil || (len(addedIDs) == 0 && len(removedIDs) == 0) {
		return
	}

	var neededLabels []string
	for _, pid := range addedIDs {
		if p, ok := promptByID[pid]; ok && p.LabelName != "" {
			neededLabels = append(neededLabels, p.LabelName)
		}
	}
	labelCache, _ := gmail.BuildLabelCache(ctx, svc, neededLabels)

	// Apply added prompts. Shares its label/action mapping with the classify path
	// (processor.ModifyForPrompt) — note it doesn't trash on add, same as before;
	// that gap is preserved as-is, not fixed here.
	var addModifies []gmail.Modify
	for _, pid := range addedIDs {
		p, ok := promptByID[pid]
		if !ok {
			continue
		}
		mod, _, _ := processor.ModifyForPrompt(p, labelCache[p.LabelName])
		mod.MessageIDs = messageIDs
		if len(mod.AddLabels) > 0 || len(mod.RemoveLabels) > 0 {
			addModifies = append(addModifies, mod)
		}
	}
	if len(addModifies) > 0 {
		_ = gmail.BatchModifyEmails(ctx, svc, addModifies)
	}

	// Reverse removed prompts. Derives from the same action→label mapping
	// ModifyForPrompt uses (see processor.ReverseModifyForPrompt) so the add and remove
	// paths can't drift apart.
	var removeModifies []gmail.Modify
	var trashReverseIDs []string
	for _, pid := range removedIDs {
		p, ok := promptByID[pid]
		if !ok {
			continue
		}
		mod, untrash := processor.ReverseModifyForPrompt(p, labelCache[p.LabelName])
		mod.MessageIDs = messageIDs
		if untrash {
			// Untrash: remove TRASH, add INBOX
			trashReverseIDs = append(trashReverseIDs, messageIDs...)
		}
		if len(mod.AddLabels) > 0 || len(mod.RemoveLabels) > 0 {
			removeModifies = append(removeModifies, mod)
		}
	}
	if len(removeModifies) > 0 {
		_ = gmail.BatchModifyEmails(ctx, svc, removeModifies)
	}
	if len(trashReverseIDs) > 0 {
		_ = gmail.BatchModifyEmails(ctx, svc, []gmail.Modify{{
			MessageIDs:   trashReverseIDs,
			AddLabels:    []string{gmail.LabelInbox},
			RemoveLabels: []string{gmail.LabelTrash},
		}})
	}
}

// enqueueImproveFlags queues each rule in improveSet for improvement instead of starting a
// round now — see db.ImproveQueueEntry's doc comment for why (a review session that flags
// the same rule from several emails used to fan out one improve+replay round per flag,
// against a corpus that barely differed between them). Shared by the single-email
// (handleRecategorize) and bulk (recategorize_bulk.go) recategorize paths so the queue-write
// shape can't drift between them.
//
// No Gmail dependency, unlike the old seedImproveSuggestions this replaced: the improve
// worker always reads the rule's example corpus fresh at Start time
// (selectExamplesForImprove, improve.go), so nothing here needs the email body — only enough
// to label the queue card (sender/subject) and to classify the flag as a miss or a wrong
// match (triggerKind, mirroring PromptSuggestion.TriggerKind's own vocabulary).
func (s *server) enqueueImproveFlags(ctx context.Context, improveSet map[int64]bool, addedIDs []int64, messageID, sender, subject, note string) {
	for pid := range improveSet {
		ref := db.QueuedEmailRef{MessageID: messageID, Sender: sender, Subject: subject, TriggerKind: improveTriggerKind(pid, addedIDs)}
		if err := s.store.EnqueueImprove(ctx, pid, ref, note); err != nil {
			slog.Error("enqueue improve", "prompt_id", pid, "err", err)
		}
	}
}

// improveTriggerKind reports why a rule was flagged for improvement: pid in addedIDs means
// the review added it — the rule missed the email (false_negative); otherwise the review
// removed it — the rule wrongly caught it (false_positive). Shared by the single-email
// (addedIDs is handleRecategorize's own diff) and bulk (addedIDs is the uniform apply-list,
// recategorize_bulk.go — every rule offered for improvement there is guaranteed to be in
// exactly one of apply/remove, since the UI only shows the improve checkbox once an action
// is chosen for it) call sites of enqueueImproveFlags, so the two can't drift apart.
func improveTriggerKind(pid int64, addedIDs []int64) string {
	if slices.Contains(addedIDs, pid) {
		return db.TriggerKindFalseNegative
	}
	return db.TriggerKindFalsePositive
}
