package graphplan

import (
	"strings"
	"testing"

	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

func TestBuildRejectsTwoRenamesToOneIndex(t *testing.T) {
	table := pgschema.Table{Schema: "app", Name: "orders"}
	column := pgschema.Column{Table: table.ObjectID(), Name: "status", Type: "text"}
	index := func(name string) pgschema.Index {
		return pgschema.Index{Table: table.ObjectID(), Name: name, Method: "btree", Parts: []pgschema.IndexPart{{Column: column.Name}}}
	}
	first, second, target := index("old_a"), index("old_b"), index("new")
	current := snapshotForTest(t, table, column, first, second)
	desired := snapshotForTest(t, table, column, target)
	pending := buildForTest(t, current, desired, nil, Options{})
	if len(pending.Questions) != 2 {
		t.Fatalf("expected both rename candidates, got %+v", pending.Questions)
	}
	answers := protocol.Answers{CurrentFingerprint: pending.CurrentFingerprint, DesiredFingerprint: pending.DesiredFingerprint}
	for _, question := range pending.Questions {
		answers.Answers = append(answers.Answers, protocol.Answer{
			Kind: question.Kind, Key: question.Key, Value: target.ObjectID().String(), QuestionFingerprint: question.ScopeFingerprint,
		})
	}
	result, err := Build(current, desired, answers, Options{})
	if err == nil || !strings.Contains(err.Error(), "more than one rename target") {
		t.Fatalf("conflicting renames produced %q, error %v", joinSQL(result), err)
	}
	answers.Answers[1].Value = "create"
	result, err = Build(current, desired, answers, Options{})
	if err != nil || result.Status != protocol.Planned || strings.Count(joinSQL(result), "RENAME TO") != 1 {
		t.Fatalf("one rename and one drop produced %q, error %v", joinSQL(result), err)
	}
}
