package graphplan

import (
	"strings"
	"testing"

	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

func TestBuildDoesNotAuthorizeTwoDropsWithOneKey(t *testing.T) {
	a := pgschema.Table{Schema: "a", Name: "b:c"}
	b := pgschema.Table{Schema: "a:b", Name: "c"}
	current := snapshotForTest(t, a, b)
	for _, desired := range []*pgschema.Snapshot{pgschema.New(), snapshotForTest(t, a)} {
		currentFP, err := current.Fingerprint()
		if err != nil {
			t.Fatal(err)
		}
		desiredFP, err := desired.Fingerprint()
		if err != nil {
			t.Fatal(err)
		}
		answers := protocol.Answers{CurrentFingerprint: currentFP, DesiredFingerprint: desiredFP,
			Answers: []protocol.Answer{{Kind: "drop", Key: a.ObjectID().String(), Value: "drop"}}}
		for _, input := range []protocol.Answers{{}, answers} {
			plan, err := Build(current, desired, input, Options{})
			if err == nil || !strings.Contains(err.Error(), "ambiguous") || len(plan.Statements) != 0 {
				t.Errorf("ambiguous key produced %q, error %v", joinSQL(plan), err)
			}
		}
	}
	// Colons alone are unambiguous.
	plan := buildForTest(t, snapshotForTest(t, a), pgschema.New(), []protocol.Answer{{Kind: "drop", Key: a.ObjectID().String(), Value: "drop"}}, Options{})
	if plan.Status != protocol.Planned || len(plan.Statements) != 1 {
		t.Fatalf("unambiguous drop = %#v", plan)
	}
}

func TestQuestionScopeIgnoresUnrelatedObjectsAndTracksParticipants(t *testing.T) {
	question := protocol.Question{
		Kind: "rename_table", Key: "table:app:old_users",
		Choices: []string{"table:app:users", "create"},
	}
	current := scopeSnapshot(t, pgschema.Table{Schema: "app", Name: "old_users"})
	desired := scopeSnapshot(t, pgschema.Table{Schema: "app", Name: "users"})
	initial := questionScopeFingerprint(question, current, desired)
	if initial == "" {
		t.Fatal("question scope fingerprint is empty")
	}

	currentWithUnrelated := scopeSnapshot(t,
		pgschema.Table{Schema: "app", Name: "old_users"},
		pgschema.Table{Schema: "app", Name: "audit_log"},
	)
	desiredWithUnrelated := scopeSnapshot(t,
		pgschema.Table{Schema: "app", Name: "users"},
		pgschema.Table{Schema: "app", Name: "audit_log"},
	)
	if got := questionScopeFingerprint(question, currentWithUnrelated, desiredWithUnrelated); got != initial {
		t.Fatalf("unrelated table changed question scope: %s != %s", got, initial)
	}

	changedDesired := scopeSnapshot(t, pgschema.Table{Schema: "app", Name: "users", Unlogged: true})
	if got := questionScopeFingerprint(question, current, changedDesired); got == initial {
		t.Fatal("participating table change did not invalidate question scope")
	}
}

func TestBuildScopesEachRequiredColumnToItsClosure(t *testing.T) {
	current, desired, _ := additiveSnapshots(t, 2, true)
	scopes := func() []string {
		t.Helper()
		plan := buildForTest(t, current, desired, nil, Options{})
		if plan.Status != protocol.NeedsInput || len(plan.Questions) != 2 {
			t.Fatalf("expected two reconciliation questions, got %#v", plan)
		}
		return []string{plan.Questions[0].ScopeFingerprint, plan.Questions[1].ScopeFingerprint}
	}
	before := scopes()
	if before[0] == "" || before[0] == before[1] {
		t.Fatalf("missing or shared scope: %v", before)
	}
	first := pgschema.ID{Kind: pgschema.KindColumn, Schema: "app", Name: "entity_0000", Part: "feature_value"}
	second := first
	second.Name = "entity_0001"
	if err := desired.AddDependency(second, first); err != nil {
		t.Fatal(err)
	}
	after := scopes()
	if after[0] == before[0] || after[1] == before[1] {
		t.Fatalf("new dependency must change both decisions: %v -> %v", before, after)
	}
}

func scopeSnapshot(t *testing.T, tables ...pgschema.Table) *pgschema.Snapshot {
	t.Helper()
	snapshot := pgschema.New()
	schema := pgschema.Schema{Name: "app"}
	if err := snapshot.Add(schema); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if err := snapshot.Add(table); err != nil {
			t.Fatal(err)
		}
		if err := snapshot.AddDependency(table.ObjectID(), schema.ObjectID()); err != nil {
			t.Fatal(err)
		}
	}
	return snapshot
}
