package graphplan

import (
	"fmt"

	"github.com/jokull/onwardpg/pgschema"
)

// ALTER TABLE appends columns. Report unreachable declaration order as
// compatibility evidence without making physical positions part of identity.
func unreachableColumnPhysicalOrder(current, desired *pgschema.Snapshot, tableRenames []renameTable, columnRenames []renameColumn) []string {
	tables := make(map[pgschema.ID]pgschema.ID, len(tableRenames))
	for _, rename := range tableRenames {
		tables[rename.from.ObjectID()] = rename.to.ObjectID()
	}
	columns := make(map[pgschema.ID]pgschema.ID, len(columnRenames))
	for _, rename := range columnRenames {
		columns[rename.from.ObjectID()] = rename.to.ObjectID()
	}

	var evidence []string
	for _, object := range current.Objects() {
		table, ok := object.(pgschema.Table)
		if !ok {
			continue
		}
		from := table.ObjectID()
		to, renamed := tables[from]
		if !renamed {
			if _, retained := desired.Object(from); !retained {
				continue
			}
			to = from
		}
		evidence = append(evidence, columnOrderEvidence(to, current.Columns(from), desired.Columns(to), columns)...)
	}
	return unionStrings(evidence, nil)
}

func columnOrderEvidence(table pgschema.ID, before, after []pgschema.Column, renames map[pgschema.ID]pgschema.ID) []string {
	// Columns sorts by position, so an unknown position sorts first.
	if len(before) == 0 || len(after) == 0 || before[0].Position <= 0 || after[0].Position <= 0 {
		return nil
	}

	// Count only retained columns. A drop or a gap in attnum does not
	// reorder the remaining columns. Zero marks a new column.
	currentOrder := make(map[pgschema.ID]int, len(after))
	for _, column := range after {
		currentOrder[column.ObjectID()] = 0
	}
	retained := 0
	for _, column := range before {
		target, renamed := renames[column.ObjectID()]
		if !renamed {
			column.Table = table
			target = column.ObjectID()
		}
		if _, exists := currentOrder[target]; exists {
			retained++
			currentOrder[target] = retained
		}
	}

	var evidence []string
	desiredOrder, lastRetainedPosition := 0, 0
	for _, column := range after {
		ordinal := currentOrder[column.ObjectID()]
		if ordinal == 0 {
			continue
		}
		desiredOrder++
		lastRetainedPosition = column.Position
		if ordinal != desiredOrder {
			evidence = append(evidence, fmt.Sprintf(
				"column_physical_order:%s.%s:retained_column:%s:current_order=%d:desired_order=%d",
				table.Schema, table.Name, column.Name, ordinal, desiredOrder,
			))
		}
	}
	for _, column := range after {
		if column.Position <= lastRetainedPosition && currentOrder[column.ObjectID()] == 0 {
			evidence = append(evidence, fmt.Sprintf(
				"column_physical_order:%s.%s:inserted_column:%s:desired=%d:last_retained=%d",
				table.Schema, table.Name, column.Name, column.Position, lastRetainedPosition,
			))
		}
	}
	return evidence
}
