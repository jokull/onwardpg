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

func applySchemaQualifier(result *protocol.Result, schema, qualifier string) error {
	var err error
	rewrite := func(sql string) string {
		if schema != qualifier && opaqueBodyUsesSchema(sql, schema) {
			err = fmt.Errorf("cannot redirect an executable body referencing schema %q through a schema qualifier", schema)
		}
		return qualifySQL(sql, schema, qualifier)
	}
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
			statement.SQL = manualWorkSQL(*statement.Manual)
		} else if strings.HasPrefix(statement.SQL, "DO $onwardpg") || slices.Contains(statement.Hazards, "trigger_function") {
			statement.SQL = qualifySQL(statement.SQL, schema, qualifier)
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
	return err
}

// PostgreSQL can store executable code as a string in any procedural
// language. Refuse to move it when it still names the source schema.
func opaqueBodyUsesSchema(sql, schema string) bool {
	var command string
	executable := false
	for i := 0; i < len(sql); {
		word, end, identifier := nextSQLToken(sql, i)
		switch {
		case sql[i] == ';':
			command, executable = "", false
		case identifier && sql[i] != '"':
			if command == "" {
				command = strings.ToUpper(word)
			}
			if command == "DO" || command == "CREATE" && (strings.EqualFold(word, "FUNCTION") || strings.EqualFold(word, "PROCEDURE")) {
				executable = true
			}
		case executable && (sql[i] == '\'' || sql[i] == '$'):
			body := sql[i:end]
			if sql[i] == '$' {
				_, body, _ = strings.Cut(body[1:], "$")
			}
			if bodyReferencesSchema(body, schema) {
				return true
			}
		}
		i = end
	}
	return false
}

// Inspect strings as well, since a procedure may execute dynamic SQL.
func bodyReferencesSchema(body, schema string) bool {
	for i := 0; i < len(body); {
		name, next, ok := catalogIdentifier(body, i)
		if !ok {
			i++
			continue
		}
		if matchesSchema(body[i], name, schema) {
			if _, _, qualified := identifierAfterDot(body, next); qualified {
				return true
			}
		}
		i = next
	}
	return false
}

func matchesSchema(first byte, name, schema string) bool {
	if first == '"' || len(name) != len(schema) {
		return name == schema
	}
	// PostgreSQL folds only ASCII letters in unquoted UTF-8 identifiers.
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != schema[i] {
			return false
		}
	}
	return true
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
		if ok && matchesSchema(sql[i], name, schema) {
			if dot, stop, found := identifierAfterDot(sql, next); found {
				if qualifier == "" {
					out.WriteString(sql[next:dot])
					out.WriteString(sql[dot+1 : stop])
				} else {
					out.WriteString(quote(qualifier))
					out.WriteString(sql[next:stop])
				}
				i = stop
				continue
			}
		}
		out.WriteString(sql[i:next])
		i = next
	}
	return out.String()
}
