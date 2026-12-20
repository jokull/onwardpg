package graphplan

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jokull/onwardpg/internal/change"
	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

// Determine the source schema before rename resolution consumes changes.
// A retained ID can have different dependencies in the two snapshots.
func schemaForQualifier(current, desired *pgschema.Snapshot, changes []change.Change, qualifier *string) (string, error) {
	if qualifier == nil {
		return "", nil
	}
	changed := make(map[pgschema.ID]bool, len(changes))
	for _, item := range changes {
		if item.ID.Kind == pgschema.KindSchema {
			return "", fmt.Errorf("schema-scoped planning does not allow schema changes (%s)", item.ID.String())
		}
		changed[item.ID] = true
	}
	names := make(map[string]bool)
	for _, snapshot := range []*pgschema.Snapshot{current, desired} {
		selected := maps.Clone(changed)
		includeClosure(selected, nil, snapshot.Dependencies)
		for id := range selected {
			if id.Schema != "" {
				names[id.Schema] = true
			}
		}
	}
	if len(names) > 1 {
		return "", fmt.Errorf("found %d schemas when migration plan is scoped to one: %q", len(names), slices.Sorted(maps.Keys(names)))
	}
	for name := range names {
		return name, nil
	}
	return "", nil
}

func applySchemaQualifier(result *protocol.Result, schema, qualifier string) {
	rewrite := func(sql string) string { return qualifySQL(sql, schema, qualifier) }
	rewriteAll := func(statements []string) []string {
		sql := slices.Clone(statements)
		for i := range sql {
			sql[i] = rewrite(sql[i])
		}
		return sql
	}
	// A manual answer's slices can also belong to the caller's receipt.
	rewriteWork := func(work protocol.ManualWork) *protocol.ManualWork {
		work.Statements = rewriteAll(work.Statements)
		work.VerificationSQL = rewriteAll(work.VerificationSQL)
		return &work
	}
	for i := range result.Statements {
		statement := &result.Statements[i]
		if statement.Manual != nil {
			statement.Manual = rewriteWork(*statement.Manual)
			statement.SQL = manualWorkStatementPhase(*statement.Manual, statement.Phase).SQL
		} else {
			statement.SQL = rewrite(statement.SQL)
		}
	}
	for i := range result.ContractGates {
		gate := &result.ContractGates[i]
		gate.BooleanSQL = rewrite(gate.BooleanSQL)
	}
	for i := range result.Reconciliations {
		if work := result.Reconciliations[i].Work; work != nil {
			result.Reconciliations[i].Work = rewriteWork(*work)
		}
	}
	for i := range result.Operations {
		operation := &result.Operations[i]
		operation.BatchTemplate = rewriteAll(operation.BatchTemplate)
		operation.CompletionSQL = rewrite(operation.CompletionSQL)
	}
}

func qualifySQL(sql, schema, qualifier string) string {
	// Our generated anonymous blocks contain executable checks. All other
	// dollar-quoted text is opaque, like an ordinary string literal.
	if strings.HasPrefix(sql, "DO $onwardpg") {
		tag, rest, ok := strings.Cut(sql[len("DO $"):], "$")
		if body, closed := strings.CutSuffix(rest, "$"+tag+"$;"); ok && closed {
			return "DO " + plpgsqlBody(qualifySQL(body, schema, qualifier))
		}
	}
	var out strings.Builder
	for i := 0; i < len(sql); {
		name, next, ok := nextSQLToken(sql, i)
		// Sequence defaults and NOT NULL lookups pass a relation name as regclass.
		if sql[i] == '\'' && strings.HasPrefix(sql[next:], "::regclass") {
			if relation, valid := parseCheckStringLiteral(sql[i:next]); valid {
				out.WriteString(literal(qualifySQL(relation, schema, qualifier)))
				i = next
				continue
			}
		}
		if ok && name == schema && next < len(sql) && sql[next] == '.' {
			if _, stop, found := catalogIdentifier(sql, next+1); found {
				if qualifier != "" {
					out.WriteString(quote(qualifier))
					out.WriteByte('.')
				}
				out.WriteString(sql[next+1 : stop])
				i = stop
				continue
			}
		}
		out.WriteString(sql[i:next])
		i = next
	}
	return out.String()
}
