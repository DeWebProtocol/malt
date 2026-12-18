package nodeapi

import "testing"

func TestRefSnapshotValidatesCompleteIdentityAndCursor(t *testing.T) {
	main := ObservedHead{DatasetID: "docs", Name: "main", Kind: "main", State: "open"}
	branch := ObservedHead{DatasetID: "docs", Name: "heads/heads/topic", Kind: "explicit", State: "open"}
	full := RefSnapshot{DefaultBranch: "main", Revision: 3, Branches: []ObservedHead{main, branch}}
	if err := full.Validate("docs", 2); err != nil {
		t.Fatal(err)
	}
	if ref, err := full.Head(branch.Name); err != nil || ref.Name != branch.Name {
		t.Fatalf("select nested ref: %+v, %v", ref, err)
	}
	if _, err := full.Head("missing"); err == nil {
		t.Fatal("selected missing ref")
	}
	hit := RefSnapshot{Revision: 2, Unchanged: true}
	if err := hit.Validate("docs", 2); err != nil {
		t.Fatal(err)
	}
	foreign := branch
	foreign.DatasetID = "other"
	bad := branch
	bad.Kind = "main"
	for _, test := range []RefSnapshot{
		{}, {Revision: 3}, {Revision: 1, Branches: full.Branches},
		{Revision: 3, Unchanged: true}, {Revision: 2, Unchanged: true, Branches: full.Branches},
		{Revision: 3, Branches: full.Branches},
		{DefaultBranch: "missing", Revision: 3, Branches: full.Branches},
		{DefaultBranch: "main", Revision: 3, Branches: []ObservedHead{main, main}},
		{DefaultBranch: "main", Revision: 3, Branches: []ObservedHead{branch}},
		{DefaultBranch: "main", Revision: 3, Branches: []ObservedHead{main, foreign}},
		{DefaultBranch: "main", Revision: 3, Branches: []ObservedHead{main, bad}},
		{DefaultBranch: "main", Revision: 3, Branches: []ObservedHead{main, {DatasetID: "docs", Kind: "conflict", Name: "conflicts/me/1", State: "open"}}},
	} {
		if err := test.Validate("docs", 2); err == nil {
			t.Errorf("accepted invalid observation %+v", test)
		}
	}
}
