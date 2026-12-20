// Package change calculates typed, semantic changes between schema graphs.
package change

import (
	"reflect"
	"slices"
	"sort"

	"github.com/jokull/onwardpg/pgschema"
)

type Kind string

const (
	Create Kind = "create"
	Drop   Kind = "drop"
	Modify Kind = "modify"
)

// Change deliberately retains typed before/after objects. SQL rendering and
// hazard policy can therefore make decisions from PostgreSQL semantics instead
// of reparsing strings emitted by a previous stage.
type Change struct {
	Kind   Kind
	ID     pgschema.ID
	Before pgschema.Object
	After  pgschema.Object
}

// Batch is an execution-order group. Creation and modification follow desired
// dependencies; drops use the reverse of current dependencies. Cyclic batches
// are preserved for the PostgreSQL planner to split with an explicit strategy
// (for example, create foreign keys after their tables).
type Batch struct {
	Changes []Change
	Cyclic  bool
}

// Between returns a deterministic, name-based semantic diff. Rename detection
// is intentionally not part of this function: a rename is ambiguous schema
// intent and is resolved by the answer protocol above this layer.
func Between(current, desired *pgschema.Snapshot) []Change {
	var changes []Change
	for _, id := range current.IDs() {
		before, _ := current.Object(id)
		after, exists := desired.Object(id)
		switch {
		case !exists:
			changes = append(changes, Change{Kind: Drop, ID: id, Before: before})
		case !objectsEqual(before, after):
			changes = append(changes, Change{Kind: Modify, ID: id, Before: before, After: after})
		}
	}
	for _, id := range desired.IDs() {
		if _, exists := current.Object(id); exists {
			continue
		}
		after, _ := desired.Object(id)
		changes = append(changes, Change{Kind: Create, ID: id, After: after})
	}
	Sort(changes)
	return changes
}

// Sort keeps the same order after the planner correlates a drop and create.
func Sort(changes []Change) {
	sort.Slice(changes, func(i, j int) bool {
		left, right := changes[i].ID.String(), changes[j].ID.String()
		if left == right {
			return changes[i].Kind < changes[j].Kind
		}
		return left < right
	})
}

func objectsEqual(before, after pgschema.Object) bool {
	beforeColumn, beforeIsColumn := before.(pgschema.Column)
	afterColumn, afterIsColumn := after.(pgschema.Column)
	if beforeIsColumn && afterIsColumn {
		// PostgreSQL preserves attnum, but ADD COLUMN cannot reproduce a
		// declarative source file's visual insertion point. Keep Position in the
		// typed snapshots for ordering and diagnostics without treating it as a
		// structural mutation.
		beforeColumn.Position, afterColumn.Position = 0, 0
		beforeColumn.NotNullConstraintName, afterColumn.NotNullConstraintName = "", ""
		return reflect.DeepEqual(beforeColumn, afterColumn)
	}
	beforeIndex, beforeIsIndex := before.(pgschema.Index)
	afterIndex, afterIsIndex := after.(pgschema.Index)
	if beforeIsIndex && afterIsIndex {
		beforeIndex.Definition, afterIndex.Definition = "", ""
		return reflect.DeepEqual(beforeIndex, afterIndex)
	}
	return reflect.DeepEqual(before, after)
}

func Schedule(current, desired *pgschema.Snapshot, changes []Change) []Batch {
	createsAndModifies := make(map[pgschema.ID]Change)
	currentIdentityModifies := make(map[pgschema.ID]Change)
	drops := make(map[pgschema.ID]Change)
	for _, item := range changes {
		switch item.Kind {
		case Drop:
			drops[item.ID] = item
		default:
			// A confirmed parent rename can turn a drop/create child pair into
			// a modification against the current identity. Schedule that work
			// from the current dependency graph so it executes before the parent
			// receives its desired identity.
			if item.Kind == Modify {
				_, inCurrent := current.Object(item.ID)
				_, inDesired := desired.Object(item.ID)
				if inCurrent && !inDesired {
					currentIdentityModifies[item.ID] = item
					continue
				}
			}
			createsAndModifies[item.ID] = item
		}
	}
	var batches []Batch
	appendBatches := func(ordered []pgschema.Batch, selected map[pgschema.ID]Change) {
		for _, batch := range ordered {
			var changes []Change
			for _, object := range batch.Objects {
				if change, exists := selected[object.ObjectID()]; exists {
					changes = append(changes, change)
				}
			}
			if len(changes) > 0 {
				batches = append(batches, Batch{Changes: changes, Cyclic: batch.Cyclic})
			}
		}
	}
	if len(createsAndModifies) > 0 {
		appendBatches(desired.Batches(), createsAndModifies)
	}
	if len(currentIdentityModifies) > 0 || len(drops) > 0 {
		ordered := current.Batches()
		if len(currentIdentityModifies) > 0 {
			appendBatches(ordered, currentIdentityModifies)
		}
		if len(drops) > 0 {
			slices.Reverse(ordered)
			appendBatches(ordered, drops)
		}
	}
	return batches
}
