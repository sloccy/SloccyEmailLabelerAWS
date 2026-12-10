package main

import (
	"testing"

	"github.com/sloccy/ollamail-aws/db"
	"github.com/sloccy/ollamail-aws/gmail"
)

func TestPlanLabelRename(t *testing.T) {
	one, two := new(int64(1)), new(int64(2))
	labels := map[int64][]gmail.Label{1: {
		{ID: "c", Name: "Receipts/Amazon"}, {ID: "p", Name: "Receipts"}, {ID: "o", Name: "Other"}, {ID: "x", Name: "ReceiptsOld"},
	}}
	prompts := []db.Prompt{
		{ID: 1, LabelName: "Receipts"},
		{ID: 2, LabelName: "Receipts/Amazon", AccountID: one},
		{ID: 3, LabelName: "Receipts", AccountID: two},
		{ID: 4, LabelName: "ReceiptsOld"},
	}

	// A global rule takes every other rule on the label, nested ones too, with it.
	plan := planLabelRename("Receipts", "Bills", 1, nil, prompts, labels)
	if plan.Refusal != "" || len(plan.Rules) != 2 || plan.Rules[0].LabelName != "Bills/Amazon" || plan.Rules[1].LabelName != "Bills" {
		t.Fatalf("global: %+v", plan)
	}
	got := plan.Labels[1]
	if len(got) != 2 || got[0] != (gmail.Label{ID: "p", Name: "Bills"}) || got[1] != (gmail.Label{ID: "c", Name: "Bills/Amazon"}) {
		t.Errorf("labels = %+v", got)
	}

	// One account's rule leaves other accounts' rules alone.
	plan = planLabelRename("Receipts", "Bills", 2, one, prompts[1:], labels)
	if plan.Refusal != "" || len(plan.Rules) != 0 {
		t.Errorf("account: %+v", plan)
	}

	for name, p := range map[string]labelRenamePlan{
		"shared with a global rule": planLabelRename("Receipts", "Bills", 3, two, prompts, labels),
		"target used by a rule": planLabelRename("Receipts", "other", 1, nil,
			append([]db.Prompt{{ID: 5, LabelName: "Other"}}, prompts...), labels),
		"inside itself": planLabelRename("Receipts", "Receipts/Old", 1, nil, prompts, labels),
	} {
		if p.Refusal == "" || len(p.Labels) != 0 || len(p.Rules) != 0 {
			t.Errorf("%s should refuse: %+v", name, p)
		}
	}
	// An unused label with the new name is cleared out of the way, not a reason to refuse.
	plan = planLabelRename("Receipts", "other", 1, nil, prompts, labels)
	if plan.Refusal != "" || len(plan.InTheWay[1]) != 1 || plan.InTheWay[1][0].ID != "o" {
		t.Errorf("in the way: %+v", plan)
	}
	// An account that no longer has the old label has nothing in the way.
	renamed := map[int64][]gmail.Label{1: {{ID: "o", Name: "Other"}}}
	if p := planLabelRename("Receipts", "Other", 1, nil, prompts[:1], renamed); p.Refusal != "" || len(p.InTheWay) != 0 {
		t.Errorf("already renamed: %+v", p)
	}
	if p := planLabelRename("Receipts", "receipts", 1, nil, prompts, labels); p.Refusal != "" {
		t.Errorf("a change of case is a rename: %s", p.Refusal)
	}
}

func TestPlanRetentionRename(t *testing.T) {
	stored := map[int64]retentionSet{
		db.AllAccountsID: {
			Rules:      []db.LabelRetention{{ID: 1, LabelName: "A", Days: 30}},
			Exemptions: []db.LabelExemption{{ID: 2, LabelName: "A/sub"}},
		},
		1: {Rules: []db.LabelRetention{{ID: 3, AccountID: 1, LabelName: "A", Days: 7}, {ID: 4, AccountID: 1, LabelName: "Z"}}},
	}

	add, remove := planRetentionRename("A", "B", nil, stored)
	if len(add.Rules) != 2 || len(add.Exemptions) != 1 || add.Exemptions[0].LabelName != "B/sub" || len(remove.Rules) != 2 || len(remove.Exemptions) != 1 {
		t.Errorf("global: add %+v remove %+v", add, remove)
	}

	// For one account: its own entry moves, the shared ones stay and are copied, and the
	// account's own age isn't overwritten by the shared one.
	add, remove = planRetentionRename("A", "B", new(int64(1)), stored)
	if len(add.Rules) != 1 || add.Rules[0].Days != 7 || add.Rules[0].AccountID != 1 {
		t.Errorf("add rules = %+v", add.Rules)
	}
	if len(add.Exemptions) != 1 || add.Exemptions[0].AccountID != 1 {
		t.Errorf("add exemptions = %+v", add.Exemptions)
	}
	if len(remove.Rules) != 1 || remove.Rules[0].ID != 3 || len(remove.Exemptions) != 0 {
		t.Errorf("remove = %+v", remove)
	}
}

func TestPlanRetentionRenameKeepsExisting(t *testing.T) {
	stored := map[int64]retentionSet{db.AllAccountsID: {Rules: []db.LabelRetention{
		{ID: 1, LabelName: "A", Days: 30}, {ID: 2, LabelName: "B", Days: 14},
	}}}
	add, remove := planRetentionRename("A", "B", nil, stored)
	if len(add.Rules) != 0 || len(remove.Rules) != 1 || remove.Rules[0].ID != 1 {
		t.Errorf("add %+v remove %+v", add.Rules, remove.Rules)
	}
}
