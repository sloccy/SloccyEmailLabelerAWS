package main

import (
	"testing"

	"github.com/sloccy/ollamail-aws/db"
)

func TestSupersede(t *testing.T) {
	const pos, neg = db.VerdictConfirmedPositive, db.VerdictConfirmedNegative
	ex := func(id int64, verdict string, missed bool) db.PromptExample {
		return db.PromptExample{ID: id, PromptID: 1, Verdict: verdict, Missed: missed, PromptVersionID: 7, Note: "old"}
	}
	resolved := ex(1, neg, true)
	resolved.ResolvedBySuggestionID = new(int64(3))

	type row struct {
		verdict string
		missed  bool
	}
	for _, tc := range []struct {
		name    string
		verdict *exampleVerdict // what the review says on its own; nil if it skips the rule
		matches bool            // rule applies after the review
		prior   []db.PromptExample
		want    *row // nil: nothing written
		removed int
		agreed  bool
	}{
		{name: "first review", verdict: &exampleVerdict{Verdict: neg, Missed: true}, want: &row{neg, true}},
		{name: "unchecked then re-checked", verdict: &exampleVerdict{Verdict: pos, Missed: true}, matches: true,
			prior: []db.PromptExample{ex(1, neg, true)}, want: &row{pos, false}, removed: 1, agreed: true},
		{name: "added then removed", verdict: &exampleVerdict{Verdict: neg, Missed: true},
			prior: []db.PromptExample{ex(1, pos, true)}, removed: 1, agreed: true},
		{name: "same correction again", verdict: &exampleVerdict{Verdict: neg},
			prior: []db.PromptExample{ex(1, neg, true)}, want: &row{neg, true}, removed: 1},
		{name: "confirm keeps a correction", verdict: &exampleVerdict{Verdict: pos}, matches: true,
			prior: []db.PromptExample{ex(1, pos, true)}, want: &row{pos, true}, removed: 1},
		{name: "already polluted pair is repaired", verdict: &exampleVerdict{Verdict: pos}, matches: true,
			prior: []db.PromptExample{ex(2, pos, true), ex(1, neg, true)}, want: &row{pos, false}, removed: 2, agreed: true},
		{name: "untouched rule already right", prior: []db.PromptExample{ex(1, neg, true)}},
		{name: "polluted add-then-remove repaired when untouched",
			prior: []db.PromptExample{ex(1, pos, true), ex(2, neg, true)}, removed: 2, agreed: true},
		{name: "resolved row with the same verdict stays", prior: []db.PromptExample{resolved}},
		{name: "changed mind after resolution", verdict: &exampleVerdict{Verdict: pos, Missed: true}, matches: true,
			prior: []db.PromptExample{resolved}, want: &row{pos, false}, removed: 1, agreed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdicts := map[int64]exampleVerdict{}
			if tc.verdict != nil {
				verdicts[1] = *tc.verdict
			}
			write, remove, agreed := supersede(db.PromptExample{MessageID: "m"}, verdicts,
				map[int64]bool{1: tc.matches}, tc.prior, map[int64]db.Prompt{1: {ID: 1, CurrentVersionID: 9}})

			if len(remove) != tc.removed || agreed[1] != tc.agreed {
				t.Errorf("removed=%d agreed=%v, want %d %v", len(remove), agreed[1], tc.removed, tc.agreed)
			}
			if tc.want == nil {
				if len(write) != 0 {
					t.Errorf("wrote %+v, want nothing", write)
				}
				return
			}
			if len(write) != 1 || write[0].Verdict != tc.want.verdict || write[0].Missed != tc.want.missed {
				t.Fatalf("wrote %+v, want %+v", write, *tc.want)
			}
			// The version that produced the original verdict, and its note, carry forward.
			wantVersion, wantNote := int64(9), ""
			if len(tc.prior) > 0 {
				wantVersion, wantNote = 7, "old"
			}
			if write[0].PromptVersionID != wantVersion || write[0].Note != wantNote || write[0].MessageID != "m" {
				t.Errorf("metadata: %+v", write[0])
			}
		})
	}
}

func TestEditExample(t *testing.T) {
	const pos, neg = db.VerdictConfirmedPositive, db.VerdictConfirmedNegative
	start := db.PromptExample{ID: 4, CreatedAt: "t", Verdict: neg, Missed: true, ResolvedBySuggestionID: new(int64(2))}

	got, ok := editExample(start, "verdict")
	if !ok || got.Verdict != pos || got.Missed || got.ResolvedBySuggestionID != nil || got.ID != 4 || got.CreatedAt != "t" {
		t.Errorf("verdict: ok=%v %+v", ok, got)
	}
	if got, ok = editExample(start, "missed"); !ok || got.Verdict != neg || got.Missed {
		t.Errorf("missed: ok=%v %+v", ok, got)
	}
	if _, ok := editExample(start, "other"); ok {
		t.Error("an unknown field should be rejected")
	}
}
