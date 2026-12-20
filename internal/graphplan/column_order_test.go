package graphplan

import (
	"slices"
	"testing"

	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

func TestBuildReportsOnlyUnreachableColumnOrdinals(t *testing.T) {
	table := pgschema.Table{Schema: "app", Name: "orders"}
	column := func(name string, position int) pgschema.Column {
		return pgschema.Column{Table: table.ObjectID(), Name: name, Type: "text", Position: position}
	}
	current := snapshotForTest(t, table, column("z", 2), column("a", 4))
	desired := snapshotForTest(t, table, column("a", 1), column("middle", 2), column("z", 3), column("tail", 4))
	result := buildForTest(t, current, desired, nil, Options{})
	want := []string{
		"column_physical_order:app.orders:inserted_column:middle:desired=2:last_retained=3",
		"column_physical_order:app.orders:retained_column:a:current_order=2:desired_order=1",
		"column_physical_order:app.orders:retained_column:z:current_order=1:desired_order=2",
	}
	if result.Status != protocol.Planned || !slices.Equal(result.Compatibility, want) {
		t.Fatalf("status %s, compatibility %v, want planned with %v", result.Status, result.Compatibility, want)
	}

	unknown := snapshotForTest(t, table, column("z", 0), column("a", 4))
	if got := buildForTest(t, unknown, desired, nil, Options{}).Compatibility; len(got) != 0 {
		t.Fatalf("inferred physical order from incomplete positions: %v", got)
	}
}
