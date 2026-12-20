// Package semantichint translates stable product intent into the planner's
// internal fingerprint-bound answer protocol. The planner remains the source
// of valid choices; hints can only consume choices which an observed graph diff
// actually produces.
package semantichint

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jokull/onwardpg/internal/graphplan"
	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

type Match struct {
	Answers []protocol.Answer
	Used    map[int]bool
}

func Decisions(questions []protocol.Question, current, desired *pgschema.Snapshot) ([]protocol.Decision, error) {
	result := make([]protocol.Decision, 0, len(questions))
	for _, question := range questions {
		choices, err := choicesForQuestion(question, current, desired)
		if err != nil {
			return nil, fmt.Errorf("decision %s:%s: %w", question.Kind, question.Key, err)
		}
		result = append(result, protocol.Decision{Choices: choices})
	}
	return result, nil
}

// MatchQuestions consumes every hint which resolves a currently reachable
// question. A hint may deliberately resolve more than one staged internal
// question: for example one semantic drop first means "not a rename" and later
// confirms the destructive removal.
func MatchQuestions(questions []protocol.Question, hints []protocol.Hint, current, desired *pgschema.Snapshot) (Match, error) {
	result := Match{Used: make(map[int]bool)}
	if len(hints) == 0 {
		return result, nil
	}
	byChoice := make(map[string][]int, len(hints))
	for index, hint := range hints {
		if err := hint.Validate(); err != nil {
			return Match{}, fmt.Errorf("hint %d: %w", index+1, err)
		}
		// Identity assertions can confirm renames. Manual work supplies the
		// contents of a choice and is validated when the answer is consumed.
		if hint.Kind == "identity" {
			hint.Kind = "rename"
		}
		hint.Work = nil
		key, err := hint.CanonicalKey()
		if err != nil {
			return Match{}, err
		}
		byChoice[key] = append(byChoice[key], index)
	}
	for _, question := range questions {
		choices, err := choicesForQuestion(question, current, desired)
		if err != nil {
			return Match{}, err
		}
		if len(choices) != len(question.Choices) {
			return Match{}, fmt.Errorf("invalid choices for %s:%s", question.Kind, question.Key)
		}
		var matched []int
		var answer protocol.Answer
		for i, choice := range choices {
			key, err := choice.Hint.CanonicalKey()
			if err != nil {
				return Match{}, err
			}
			for _, index := range byChoice[key] {
				matched = append(matched, index+1)
				answer = answerForChoice(question, question.Choices[i], hints[index])
			}
		}
		switch len(matched) {
		case 0:
			continue
		case 1:
			result.Used[matched[0]-1] = true
			result.Answers = append(result.Answers, answer)
		default:
			slices.Sort(matched)
			return Match{}, fmt.Errorf("contradictory hints %v resolve %s:%s", matched, question.Kind, question.Key)
		}
	}
	return result, nil
}

func choicesForQuestion(question protocol.Question, current, desired *pgschema.Snapshot) ([]protocol.DecisionChoice, error) {
	if isIdentityRenameQuestion(question.Kind) {
		from, ok := findID(current, question.Key)
		if !ok {
			return nil, fmt.Errorf("current rename object %q is missing", question.Key)
		}
		object, fromName, err := reference(from)
		if err != nil {
			return nil, err
		}
		var result []protocol.DecisionChoice
		for _, value := range question.Choices {
			if value == "preserve" {
				result = append(result, protocol.DecisionChoice{
					Hint: protocol.Hint{Kind: "preserve", Object: object, Name: fromName},
				})
				continue
			}
			if value == "create" {
				result = append(result, protocol.DecisionChoice{
					Hint:    protocol.Hint{Kind: "drop", Object: object, Name: fromName},
					Hazards: notRenamedHazards(current, from),
				})
				continue
			}
			to, ok := findID(desired, value)
			if !ok {
				return nil, fmt.Errorf("desired rename candidate %q is missing", value)
			}
			toObject, toName, err := reference(to)
			if err != nil {
				return nil, err
			}
			if toObject != object {
				return nil, fmt.Errorf("rename changes object kind from %s to %s", object, toObject)
			}
			result = append(result, protocol.DecisionChoice{Hint: protocol.Hint{
				Kind: "rename", Object: object, From: fromName, To: toName,
			}})
		}
		return result, nil
	}

	id, ok := findID(current, question.Key)
	if !ok {
		id, ok = findID(desired, question.Key)
	}
	if !ok {
		return nil, fmt.Errorf("participating object %q is missing", question.Key)
	}
	object, name, err := reference(id)
	if err != nil {
		return nil, err
	}
	switch question.Kind {
	case "drop":
		return []protocol.DecisionChoice{{
			Hint: protocol.Hint{Kind: "drop", Object: object, Name: name}, Hazards: dropHazards(current, id),
		}}, nil
	case "type_change":
		result := make([]protocol.DecisionChoice, 0, len(question.Choices))
		for _, strategy := range question.Choices {
			hazards := []string{"manual_sql"}
			if strategy == "split_plan" {
				hazards = []string{"additional_deployment"}
			}
			result = append(result, protocol.DecisionChoice{Hint: protocol.Hint{
				Kind: "type_change", Name: name, Strategy: strategy,
			}, Hazards: hazards})
		}
		return result, nil
	case "set_not_null":
		result := make([]protocol.DecisionChoice, 0, len(question.Choices))
		for _, strategy := range question.Choices {
			hazards := []string{"access_exclusive_lock"}
			if strategy != "direct" {
				hazards = []string{"table_scan", "staged_rollout"}
			}
			result = append(result, protocol.DecisionChoice{Hint: protocol.Hint{
				Kind: "rollout", Name: name, Strategy: strategy,
			}, Hazards: hazards})
		}
		return result, nil
	case "rename_backfill_strategy":
		result := make([]protocol.DecisionChoice, 0, len(question.Choices))
		for _, strategy := range question.Choices {
			hazards := []string{"manual_sql"}
			if strategy == "single_transaction" {
				hazards = []string{"unbounded_update", "long_transaction", "wal_volume", "replica_lag"}
			} else if strategy == "direct_rename" {
				hazards = []string{"single_deployment_cutover", "application_compatibility", "access_exclusive_lock"}
			} else if strategy == "split_plan" {
				hazards = []string{"additional_deployment"}
			}
			result = append(result, protocol.DecisionChoice{Hint: protocol.Hint{
				Kind: "rename_backfill", Name: name, Strategy: strategy,
			}, Hazards: hazards})
		}
		return result, nil
	case "reconcile_contract":
		result := make([]protocol.DecisionChoice, 0, len(question.Choices))
		for _, strategy := range question.Choices {
			hazards := []string{"contract_readiness_gate"}
			if strategy == "manual_sql" {
				hazards = append(hazards, "manual_sql")
			} else if strategy == "split_plan" {
				hazards = append(hazards, "additional_deployment")
			}
			result = append(result, protocol.DecisionChoice{Hint: protocol.Hint{
				Kind: "reconcile", Object: object, Name: name, Strategy: strategy,
			}, Hazards: hazards})
		}
		return result, nil
	}

	if question.IsManual() {
		return []protocol.DecisionChoice{{Hint: protocol.Hint{
			Kind: "manual_sql", Action: question.Kind, Object: object, Name: name,
		}, Hazards: []string{"manual_sql"}}}, nil
	}

	if len(question.Choices) != 1 || question.AllowsFreeform {
		return nil, fmt.Errorf("question shape has no semantic hint mapping")
	}
	return []protocol.DecisionChoice{{
		Hint:    protocol.Hint{Kind: "confirm", Action: question.Kind, Object: object, Name: name},
		Hazards: confirmationHazards(question.Kind),
	}}, nil
}

func answerForChoice(question protocol.Question, value string, hint protocol.Hint) protocol.Answer {
	answer := protocol.Answer{
		Kind: question.Kind, Key: question.Key, Value: value,
		QuestionFingerprint: question.ScopeFingerprint, Manual: hint.Work,
	}
	if hint.Kind != "manual_sql" || hint.Work != nil {
		return answer
	}
	displayName := strings.Join(hint.Name, ".")
	answer.Manual = &protocol.ManualWork{
		Summary:       "Provide reviewed " + question.Kind + " SQL for " + displayName,
		ExecutionMode: protocol.ManualTransactionalOnce,
		Statements: []string{
			"-- ONWARDPG TODO: replace this comment with reviewed SQL for " + question.Kind + " on " + displayName + ".\n" +
				"-- Planner analysis: " + question.Message + "\n" +
				"-- Expected effect: complete the named operation and converge to the desired catalog state.",
		},
	}
	if manualQuestionNeedsProductVerification(question.Kind) {
		answer.Manual.VerificationSQL = []string{
			"SELECT false /* ONWARDPG TODO: replace with an exact boolean postcondition */",
		}
	}
	return answer
}

func manualQuestionNeedsProductVerification(kind string) bool {
	switch kind {
	case "rename_backfill", "backfill_not_null":
		// These paths already render an exact generated equality/NULL assertion
		// after the reviewed work. A second comment-encoded verifier only creates
		// an undocumented editing contract and can contradict the real gate.
		return false
	default:
		return true
	}
}

func isIdentityRenameQuestion(kind string) bool {
	return strings.HasPrefix(kind, "rename_") && kind != "rename_compatibility_bridge" && kind != "rename_backfill_strategy" && kind != "rename_backfill"
}

func confirmationHazards(kind string) []string {
	switch kind {
	case "drop_identity", "rebuild_materialized_view":
		return []string{"data_loss"}
	case "alter_policy", "replace_policy", "relax_row_security", "revoke_grant_option":
		return []string{"authorization_change"}
	default:
		return nil
	}
}

// dropHazards names what the drop of one current object gives up. An object
// that the current snapshot does not hold keeps the most severe label.
func dropHazards(current *pgschema.Snapshot, id pgschema.ID) []string {
	if current != nil {
		if object, exists := current.Object(id); exists {
			return graphplan.DropDecisionHazards(current, object)
		}
	}
	return []string{"data_loss"}
}

// notRenamedHazards names what the answer "this is not a rename" costs. For an
// index the answer means a second build of the same index under the new name.
func notRenamedHazards(current *pgschema.Snapshot, id pgschema.ID) []string {
	hazards := dropHazards(current, id)
	if id.Kind != pgschema.KindIndex {
		return hazards
	}
	result := []string{"index_rebuild"}
	for _, hazard := range hazards {
		if hazard != graphplan.HazardSlowerQueries {
			result = append(result, hazard)
		}
	}
	return result
}

func findID(snapshot *pgschema.Snapshot, value string) (pgschema.ID, bool) {
	if snapshot == nil {
		return pgschema.ID{}, false
	}
	ids := snapshot.IDsForKey(value)
	if len(ids) != 1 {
		return pgschema.ID{}, false
	}
	return ids[0], true
}

func reference(id pgschema.ID) (string, []string, error) {
	var name []string
	switch id.Kind {
	case pgschema.KindSchema:
		name = []string{id.Name}
	case pgschema.KindColumn, pgschema.KindConstraint, pgschema.KindIndex, pgschema.KindTrigger, pgschema.KindPolicy, pgschema.KindPrivilege:
		name = []string{id.Schema, id.Name, id.Part}
	case pgschema.KindRoutine:
		name = []string{id.Schema, id.Name, id.Signature}
	default:
		name = []string{id.Schema, id.Name}
	}
	if id.Kind == "" || id.Name == "" {
		return "", nil, fmt.Errorf("invalid graph object identity %#v", id)
	}
	return string(id.Kind), name, nil
}
