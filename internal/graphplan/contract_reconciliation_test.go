package graphplan

import (
	"strings"
	"testing"

	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

func TestUnsupportedPlanDoesNotRetainPartialReconciliations(t *testing.T) {
	table := pgschema.Table{Schema: "app", Name: "orders"}
	before := pgschema.Column{Table: table.ObjectID(), Name: "age", Type: "text"}
	after := before
	after.Type = "integer"
	required := pgschema.Column{Table: table.ObjectID(), Name: "status", Type: "text", NotNull: true}
	current := snapshotForTest(t, table, before)
	desired := snapshotForTest(t, table, after, required)
	plan := buildForTest(t, current, desired, []protocol.Answer{
		{Kind: "type_change", Key: after.ObjectID().String(), Value: "split_plan"},
		{Kind: "reconcile_contract", Key: required.ObjectID().String(), Value: "assert_only"},
	}, Options{})
	if plan.Status != protocol.Unsupported || len(plan.Guidance) == 0 || len(plan.Unsupported) == 0 {
		t.Fatalf("missing split-plan guidance: %#v", plan)
	}
	if len(plan.Statements)+len(plan.Batches)+len(plan.ContractGates)+len(plan.Reconciliations)+len(plan.Operations) != 0 {
		t.Fatalf("unsupported plan retained work: %#v", plan)
	}
}

func TestContractReconciliationAssertOnlyCreatesOrderedGates(t *testing.T) {
	current, desired := checkReconciliationSnapshots(t)
	pending, err := Build(current, desired, protocol.Answers{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != protocol.NeedsInput || len(pending.Questions) != 1 || pending.Questions[0].Kind != "reconcile_contract" {
		t.Fatalf("reconciliation question=%#v", pending)
	}
	question := pending.Questions[0]
	answers := protocol.Answers{
		CurrentFingerprint: pending.CurrentFingerprint, DesiredFingerprint: pending.DesiredFingerprint,
		Answers: []protocol.Answer{{Kind: question.Kind, Key: question.Key, Value: "assert_only", QuestionFingerprint: question.ScopeFingerprint}},
	}
	plan, err := Build(current, desired, answers, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Status != protocol.Planned || len(plan.ContractGates) != 2 || len(plan.Reconciliations) != 1 {
		t.Fatalf("gated plan=%#v", plan)
	}
	dataGate := gateByKind(t, plan.ContractGates, "data_assertion")
	if !strings.Contains(dataGate.BooleanSQL, `WHERE (tier = 'open') IS FALSE`) {
		t.Fatalf("CHECK gate does not preserve CHECK false-only semantics: %#v", dataGate)
	}
	addAt, assertionAt, validateAt := -1, -1, -1
	for index, statement := range plan.Statements {
		switch {
		case strings.Contains(statement.SQL, "ADD CONSTRAINT"):
			addAt = index
			if !containsString(statement.RequiresGates, "writers:legacy") || containsString(statement.RequiresGates, dataGate.ID) {
				t.Fatalf("NOT VALID fence gate requirements=%#v", statement)
			}
		case strings.Contains(statement.SQL, "DO $onwardpg$"):
			assertionAt = index
		case strings.Contains(statement.SQL, "VALIDATE CONSTRAINT"):
			validateAt = index
			if !containsString(statement.RequiresGates, dataGate.ID) || !containsString(statement.RequiresGates, "writers:legacy") {
				t.Fatalf("validation gate requirements=%#v", statement)
			}
		}
	}
	if addAt < 0 || assertionAt <= addAt || validateAt <= assertionAt {
		t.Fatalf("contract fence/assert/validate order=%#v", plan.Statements)
	}
}

func TestNotEnforcedConstraintIsNotClassifiedAsRestoredEnforcement(t *testing.T) {
	for _, sql := range []string{
		`ALTER TABLE "app"."people" ADD CONSTRAINT "age_check" CHECK (age > 0) NOT ENFORCED;`,
		`ALTER TABLE "app"."people" ADD CONSTRAINT "team_fkey" FOREIGN KEY (team_id) REFERENCES "app"."teams" (id) NOT ENFORCED;`,
	} {
		if restoresContractEnforcement(strings.ToUpper(sql)) {
			t.Fatalf("NOT ENFORCED constraint was classified as restored enforcement: %s", sql)
		}
	}
	if !restoresContractEnforcement(`ALTER TABLE "APP"."PEOPLE" ADD CONSTRAINT "AGE_CHECK" CHECK (AGE > 0);`) {
		t.Fatal("ordinary enforced CHECK was not classified as restored enforcement")
	}
}

func TestContractReconciliationManualReusesExactGeneratedBoolean(t *testing.T) {
	current, desired := checkReconciliationSnapshots(t)
	pending, err := Build(current, desired, protocol.Answers{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	first := pending.Questions[0]
	answers := protocol.Answers{
		CurrentFingerprint: pending.CurrentFingerprint, DesiredFingerprint: pending.DesiredFingerprint,
		Answers: []protocol.Answer{{Kind: first.Kind, Key: first.Key, Value: "manual_sql", QuestionFingerprint: first.ScopeFingerprint}},
	}
	pending, err = Build(current, desired, answers, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if pending.Status != protocol.NeedsInput || len(pending.Questions) != 1 || pending.Questions[0].Kind != "reconcile_contract_sql" {
		t.Fatalf("manual reconciliation question=%#v", pending)
	}
	manual := pending.Questions[0]
	if !strings.Contains(manual.Message, "generated read-only Boolean contract gate") || strings.Contains(manual.Message, "at least one read-only Boolean verification query") {
		t.Fatalf("manual reconciliation prompt obscures generated verification: %q", manual.Message)
	}
	answers.Answers = append(answers.Answers, protocol.Answer{
		Kind: manual.Kind, Key: manual.Key, Value: "provided", QuestionFingerprint: manual.ScopeFingerprint,
		Manual: &protocol.ManualWork{Summary: "normalize legacy tier", ExecutionMode: "transactional", Statements: []string{"UPDATE public.delivery SET tier = 'open' WHERE tier = 'legacy';"}},
	})
	planned, err := Build(current, desired, answers, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if planned.Status != protocol.Planned || len(planned.Reconciliations) != 1 || planned.Reconciliations[0].Work == nil || len(planned.Reconciliations[0].Work.VerificationSQL) != 1 {
		t.Fatalf("manual reconciliation did not retain the generated gate: %#v", planned)
	}
	if strings.Contains(planned.Reconciliations[0].Work.VerificationSQL[0], "ONWARDPG TODO") {
		t.Fatalf("exact catalog-derived gate remained an edit placeholder: %#v", planned.Reconciliations[0].Work)
	}
}

func TestContractReconciliationManualPromptRequiresQueryWithoutGeneratedGate(t *testing.T) {
	id := (pgschema.Constraint{Table: (pgschema.Table{Schema: "public", Name: "delivery"}).ObjectID(), Name: "delivery_exclusion"}).ObjectID()
	spec := reconciliationSpec{ChangeID: id, TransitionID: id.String()}
	question := reconciliationManualQuestion(spec, "current", "desired")
	if !strings.Contains(question.Message, "at least one read-only Boolean verification query") || strings.Contains(question.Message, "generated read-only Boolean contract gate") {
		t.Fatalf("manual-only reconciliation prompt lost required query: %q", question.Message)
	}
}

func TestForeignKeyReadinessBooleanPreservesMatchSemantics(t *testing.T) {
	referenced := (pgschema.Table{Schema: "app", Name: "parents"}).ObjectID()
	constraint := pgschema.Constraint{
		Table: (pgschema.Table{Schema: "app", Name: "children"}).ObjectID(), Name: "children_parent_fkey", Type: pgschema.ConstraintForeign,
		Reference: &referenced, ForeignKeyColumns: []string{"tenant_id", "parent_id"}, ReferencedColumns: []string{"tenant_id", "id"},
		ForeignKeyEqualityOperators: []pgschema.ForeignKeyOperator{{Schema: "pg_catalog", Name: "="}, {Schema: "pg_catalog", Name: "="}},
		ForeignKeyMatch:             pgschema.ForeignKeyMatchSimple,
	}
	simple, ok := foreignKeyReadinessBoolean(constraint)
	if !ok || !strings.Contains(simple, `local_row."tenant_id" IS NULL OR local_row."parent_id" IS NULL`) ||
		!strings.Contains(simple, `referenced_row."id" OPERATOR("pg_catalog".=) local_row."parent_id"`) {
		t.Fatalf("MATCH SIMPLE probe=%q ok=%v", simple, ok)
	}
	constraint.ForeignKeyMatch = pgschema.ForeignKeyMatchFull
	full, ok := foreignKeyReadinessBoolean(constraint)
	if !ok || !strings.Contains(full, "AND NOT") || !strings.Contains(full, "OR (NOT") {
		t.Fatalf("MATCH FULL probe=%q ok=%v", full, ok)
	}
	constraint.ForeignKeyMatch = pgschema.ForeignKeyMatchPartial
	if query, ok := foreignKeyReadinessBoolean(constraint); ok || query != "" {
		t.Fatalf("MATCH PARTIAL must remain manual: %q %v", query, ok)
	}
}

func TestReconciliationScopeSurvivesUnrelatedChangeButRejectsDependencyChange(t *testing.T) {
	current, desired := checkReconciliationSnapshots(t)
	old, err := Build(current, desired, protocol.Answers{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	question := old.Questions[0]
	previous := protocol.Answers{
		CurrentFingerprint: old.CurrentFingerprint, DesiredFingerprint: old.DesiredFingerprint,
		Answers: []protocol.Answer{{Kind: question.Kind, Key: question.Key, Value: "assert_only", QuestionFingerprint: question.ScopeFingerprint}},
	}
	unrelated := pgschema.Table{Schema: "public", Name: "audit_log"}
	if err := current.Add(unrelated); err != nil {
		t.Fatal(err)
	}
	if err := desired.Add(unrelated); err != nil {
		t.Fatal(err)
	}
	withUnrelated, err := Build(current, desired, protocol.Answers{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rebound, err := protocol.RebindAnswers(previous, old.Questions, withUnrelated.Questions, withUnrelated.CurrentFingerprint, withUnrelated.DesiredFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if len(rebound.Carried) != 1 || len(rebound.Invalidated) != 0 {
		t.Fatalf("unrelated object invalidated reconciliation: %#v", rebound)
	}
	dependency := pgschema.Column{Table: (pgschema.Table{Schema: "public", Name: "delivery"}).ObjectID(), Name: "region", Type: "text"}
	if err := desired.Add(dependency); err != nil {
		t.Fatal(err)
	}
	if err := desired.AddDependency(dependency.ObjectID(), dependency.Table); err != nil {
		t.Fatal(err)
	}
	constraintID := (pgschema.Constraint{Table: dependency.Table, Name: "delivery_tier_check"}).ObjectID()
	if err := desired.AddDependency(constraintID, dependency.ObjectID()); err != nil {
		t.Fatal(err)
	}
	withDependency, err := Build(current, desired, protocol.Answers{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rebound, err = protocol.RebindAnswers(previous, old.Questions, withDependency.Questions, withDependency.CurrentFingerprint, withDependency.DesiredFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if len(rebound.Carried) != 0 || len(rebound.Invalidated) != 1 || rebound.Invalidated[0].Reason != "question_scope_changed" {
		t.Fatalf("dependency change retained stale reconciliation: %#v", rebound)
	}
}

func gateByKind(t *testing.T, gates []protocol.ContractGate, kind string) protocol.ContractGate {
	t.Helper()
	for _, gate := range gates {
		if gate.Kind == kind {
			return gate
		}
	}
	t.Fatalf("gate kind %q absent from %#v", kind, gates)
	return protocol.ContractGate{}
}

func checkReconciliationSnapshots(t *testing.T) (*pgschema.Snapshot, *pgschema.Snapshot) {
	t.Helper()
	current, desired := pgschema.New(), pgschema.New()
	table := pgschema.Table{Schema: "public", Name: "delivery"}
	column := pgschema.Column{Table: table.ObjectID(), Name: "tier", Type: "text"}
	before := pgschema.Constraint{Table: table.ObjectID(), Name: "delivery_tier_check", Type: pgschema.ConstraintCheck, Definition: `CHECK (tier IN ('open', 'legacy'))`, CheckExpression: `tier IN ('open', 'legacy')`, Validated: true}
	after := before
	after.Definition = `CHECK (tier = 'open')`
	after.CheckExpression = `tier = 'open'`
	for _, pair := range []struct {
		snapshot   *pgschema.Snapshot
		constraint pgschema.Constraint
	}{{current, before}, {desired, after}} {
		for _, object := range []pgschema.Object{table, column, pair.constraint} {
			if err := pair.snapshot.Add(object); err != nil {
				t.Fatal(err)
			}
		}
		if err := pair.snapshot.AddDependency(column.ObjectID(), table.ObjectID()); err != nil {
			t.Fatal(err)
		}
		if err := pair.snapshot.AddDependency(pair.constraint.ObjectID(), table.ObjectID()); err != nil {
			t.Fatal(err)
		}
		if err := pair.snapshot.AddDependency(pair.constraint.ObjectID(), column.ObjectID()); err != nil {
			t.Fatal(err)
		}
	}
	return current, desired
}

func buildWithAssertOnlyReconciliations(t *testing.T, current, desired *pgschema.Snapshot, options Options) protocol.Result {
	t.Helper()
	answers := protocol.Answers{}
	for attempt := 0; attempt < 4; attempt++ {
		plan, err := Build(current, desired, answers, options)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Status != protocol.NeedsInput {
			return plan
		}
		if answers.CurrentFingerprint == "" {
			answers.CurrentFingerprint, answers.DesiredFingerprint = plan.CurrentFingerprint, plan.DesiredFingerprint
		}
		for _, question := range plan.Questions {
			if question.Kind != "reconcile_contract" || !containsString(question.Choices, "assert_only") {
				t.Fatalf("question requires an explicit non-assert reconciliation: %#v", question)
			}
			answers.Answers = append(answers.Answers, protocol.Answer{Kind: question.Kind, Key: question.Key, Value: "assert_only", QuestionFingerprint: question.ScopeFingerprint})
		}
	}
	t.Fatal("reconciliation questions did not converge")
	return protocol.Result{}
}

func buildWithManualReconciliation(t *testing.T, current, desired *pgschema.Snapshot, options Options, cleanupSQL, verificationSQL string) protocol.Result {
	t.Helper()
	answers := protocol.Answers{}
	for attempt := 0; attempt < 5; attempt++ {
		plan, err := Build(current, desired, answers, options)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Status != protocol.NeedsInput {
			return plan
		}
		if answers.CurrentFingerprint == "" {
			answers.CurrentFingerprint, answers.DesiredFingerprint = plan.CurrentFingerprint, plan.DesiredFingerprint
		}
		for _, question := range plan.Questions {
			switch question.Kind {
			case "reconcile_contract":
				answers.Answers = append(answers.Answers, protocol.Answer{Kind: question.Kind, Key: question.Key, Value: "manual_sql", QuestionFingerprint: question.ScopeFingerprint})
			case "reconcile_contract_sql":
				answers.Answers = append(answers.Answers, protocol.Answer{
					Kind: question.Kind, Key: question.Key, Value: "provided", QuestionFingerprint: question.ScopeFingerprint,
					Manual: &protocol.ManualWork{Summary: "reconcile overlap rows", ExecutionMode: "transactional", Statements: []string{cleanupSQL}, VerificationSQL: []string{verificationSQL}},
				})
			default:
				t.Fatalf("unexpected question during manual reconciliation: %#v", question)
			}
		}
	}
	t.Fatal("manual reconciliation questions did not converge")
	return protocol.Result{}
}

// A new UNIQUE key whose columns contain the table's primary key can never
// reject a row: it is installed in expand without a gate, and a foreign key
// from a new table that references it stays in expand too.
func TestUniqueKeyImpliedByPrimaryKeyNeedsNoGate(t *testing.T) {
	build := func(t *testing.T, uniqueColumns []string) (protocol.Result, string) {
		t.Helper()
		current, desired := pgschema.New(), pgschema.New()
		schema := pgschema.Schema{Name: "public"}
		quotes := pgschema.Table{Schema: "public", Name: "checkout_quote"}
		columns := []pgschema.Column{
			{Table: quotes.ObjectID(), Name: "id", Position: 1, Type: "text", NotNull: true},
			{Table: quotes.ObjectID(), Name: "trip_id", Position: 2, Type: "text"},
			{Table: quotes.ObjectID(), Name: "company", Position: 3, Type: "text", NotNull: true},
			{Table: quotes.ObjectID(), Name: "currency", Position: 4, Type: "text", NotNull: true},
		}
		primary := pgschema.Constraint{Table: quotes.ObjectID(), Name: "checkout_quote_pkey", Type: pgschema.ConstraintPrimary, Definition: "PRIMARY KEY (id)", Validated: true}
		primaryIndex := pgschema.Index{Table: quotes.ObjectID(), Name: "checkout_quote_pkey", Constraint: "checkout_quote_pkey", Unique: true, Primary: true, Method: "btree", Parts: []pgschema.IndexPart{{Column: "id"}}}
		for _, snapshot := range []*pgschema.Snapshot{current, desired} {
			objects := []pgschema.Object{schema, quotes, primary, primaryIndex}
			for _, column := range columns {
				objects = append(objects, column)
			}
			for _, object := range objects {
				if err := snapshot.Add(object); err != nil {
					t.Fatal(err)
				}
			}
			edges := [][2]pgschema.ID{{quotes.ObjectID(), schema.ObjectID()}, {primary.ObjectID(), quotes.ObjectID()}, {primary.ObjectID(), primaryIndex.ObjectID()}, {primaryIndex.ObjectID(), quotes.ObjectID()}, {primaryIndex.ObjectID(), columns[0].ObjectID()}}
			for _, column := range columns {
				edges = append(edges, [2]pgschema.ID{column.ObjectID(), quotes.ObjectID()})
			}
			for _, edge := range edges {
				if err := snapshot.AddDependency(edge[0], edge[1]); err != nil {
					t.Fatal(err)
				}
			}
		}
		parts := make([]pgschema.IndexPart, 0, len(uniqueColumns))
		for _, column := range uniqueColumns {
			parts = append(parts, pgschema.IndexPart{Column: column})
		}
		unique := pgschema.Constraint{Table: quotes.ObjectID(), Name: "quote_key", Type: pgschema.ConstraintUnique, Definition: "UNIQUE (" + strings.Join(uniqueColumns, ", ") + ")", Validated: true}
		uniqueIndex := pgschema.Index{Table: quotes.ObjectID(), Name: "quote_key", Constraint: "quote_key", Unique: true, Method: "btree", Parts: parts}
		dues := pgschema.Table{Schema: "public", Name: "payment_due"}
		dueColumns := []pgschema.Column{
			{Table: dues.ObjectID(), Name: "id", Position: 1, Type: "text", NotNull: true},
			{Table: dues.ObjectID(), Name: "quote_id", Position: 2, Type: "text", NotNull: true},
			{Table: dues.ObjectID(), Name: "trip_id", Position: 3, Type: "text"},
			{Table: dues.ObjectID(), Name: "company", Position: 4, Type: "text", NotNull: true},
			{Table: dues.ObjectID(), Name: "currency", Position: 5, Type: "text", NotNull: true},
		}
		foreign := pgschema.Constraint{
			Table: dues.ObjectID(), Name: "payment_due_quote_fk", Type: pgschema.ConstraintForeign,
			Definition: "FOREIGN KEY (quote_id, trip_id, company, currency) REFERENCES public.checkout_quote(id, trip_id, company, currency)",
			Reference:  ptrID(quotes.ObjectID()), Validated: true,
		}
		objects := []pgschema.Object{unique, uniqueIndex, dues, foreign}
		for _, column := range dueColumns {
			objects = append(objects, column)
		}
		for _, object := range objects {
			if err := desired.Add(object); err != nil {
				t.Fatal(err)
			}
		}
		edges := [][2]pgschema.ID{{unique.ObjectID(), quotes.ObjectID()}, {unique.ObjectID(), uniqueIndex.ObjectID()}, {uniqueIndex.ObjectID(), quotes.ObjectID()}, {dues.ObjectID(), schema.ObjectID()}, {foreign.ObjectID(), dues.ObjectID()}, {foreign.ObjectID(), unique.ObjectID()}}
		for _, column := range dueColumns {
			edges = append(edges, [2]pgschema.ID{column.ObjectID(), dues.ObjectID()})
		}
		for _, column := range uniqueColumns {
			edges = append(edges, [2]pgschema.ID{uniqueIndex.ObjectID(), pgschema.Column{Table: quotes.ObjectID(), Name: column}.ObjectID()})
		}
		for _, edge := range edges {
			if err := desired.AddDependency(edge[0], edge[1]); err != nil {
				t.Fatal(err)
			}
		}
		result, err := Build(current, desired, protocol.Answers{}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return result, foreign.ObjectID().String()
	}

	t.Run("key contains the primary key", func(t *testing.T) {
		result, _ := build(t, []string{"id", "trip_id", "company", "currency"})
		if result.Status != protocol.Planned {
			t.Fatalf("implied unique key must not ask for reconciliation or block: %#v", result)
		}
		uniqueSeen, foreignSeen := false, false
		for _, statement := range result.Statements {
			switch {
			case strings.Contains(statement.SQL, `ADD CONSTRAINT "quote_key"`):
				uniqueSeen = true
				if statement.Phase != protocol.PhaseExpand || !containsString(statement.Hazards, "unique_implied_by_existing_key:checkout_quote_pkey") {
					t.Fatalf("implied unique key must be expand work with its proof: %#v", statement)
				}
			case strings.Contains(statement.SQL, `ADD CONSTRAINT "payment_due_quote_fk"`):
				foreignSeen = true
				if statement.Phase != protocol.PhaseExpand {
					t.Fatalf("a new table's foreign key to the implied key must stay in expand: %#v", statement)
				}
			}
		}
		if !uniqueSeen || !foreignSeen {
			t.Fatalf("expected the unique key and the foreign key in the plan: %#v", result.Statements)
		}
	})
	t.Run("key without the primary key keeps its gate", func(t *testing.T) {
		result, _ := build(t, []string{"trip_id", "company"})
		if result.Status != protocol.NeedsInput || len(result.Questions) != 1 || result.Questions[0].Kind != "reconcile_contract" || result.Questions[0].Key != "constraint:public:checkout_quote:quote_key" {
			t.Fatalf("a unique key the primary key does not imply still needs reconciliation: %#v", result)
		}
	})
}

func TestBuildConstraintCommentsDoNotRequireDataDecisions(t *testing.T) {
	table := pgschema.Table{Schema: "app", Name: "orders"}
	for _, kind := range []pgschema.ConstraintType{pgschema.ConstraintCheck, pgschema.ConstraintForeign, pgschema.ConstraintPrimary} {
		before := pgschema.Constraint{Table: table.ObjectID(), Name: "rule", Type: kind, Validated: true}
		after := before
		after.Comment = stringPointer("only a comment")
		result := buildForTest(t, snapshotForTest(t, table, before), snapshotForTest(t, table, after), nil, Options{})
		if result.Status != protocol.Planned || len(result.ContractGates) != 0 || len(result.Statements) != 1 || result.Statements[0].SQL != `COMMENT ON CONSTRAINT "rule" ON "app"."orders" IS 'only a comment';` {
			t.Errorf("%s comment should stand alone: %s, %s", kind, result.Status, joinSQL(result))
		}
	}
}

func TestBuildConstraintStagesValidationEvenWithClauseWordsInALiteral(t *testing.T) {
	table := pgschema.Table{Schema: "app", Name: "orders"}
	column := pgschema.Column{Table: table.ObjectID(), Name: "status", Type: "text"}
	expression := "status <> 'x NOT VALID y NOT ENFORCED z VALIDATE CONSTRAINT'"
	check := pgschema.Constraint{Table: table.ObjectID(), Name: "rule", Type: pgschema.ConstraintCheck, Validated: true,
		Definition: "CHECK (" + expression + ")", CheckExpression: expression}
	result := buildForTest(t, snapshotForTest(t, table, column), snapshotForTest(t, table, column, check),
		[]protocol.Answer{{Kind: "reconcile_contract", Key: check.ObjectID().String(), Value: "assert_only"}}, Options{})
	if result.Status != protocol.Planned || len(result.Statements) != 3 || !strings.HasSuffix(result.Statements[0].SQL, check.Definition+" NOT VALID;") ||
		result.Statements[0].ContractDisposition != "write_fence" || !strings.HasPrefix(result.Statements[1].SQL, "DO ") ||
		result.Statements[2].ContractDisposition != "gated_restoration" {
		t.Fatalf("expected fence, assertion and gated validation, got %s %v: %s", result.Status, result.Unsupported, joinSQL(result))
	}
}
