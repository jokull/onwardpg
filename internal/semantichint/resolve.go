package semantichint

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jokull/onwardpg/internal/graphplan"
	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

// Resolution is the complete evidence produced while consuming semantic hints
// through the planner's dependency-ordered question stages.
type Resolution struct {
	Result    protocol.Result
	Answers   protocol.Answers
	Questions []protocol.Question
	Hints     []protocol.Hint
	Deferred  []protocol.Hint
}

// Resolve plans from snapshots using only semantic hints. It is shared by
// high-level CLI surfaces which do not have a stored bundle decision history.
func Resolve(current, desired *pgschema.Snapshot, hints []protocol.Hint, options graphplan.Options) (Resolution, error) {
	if err := protocol.ValidateHints(hints); err != nil {
		return Resolution{}, err
	}
	identityUsed, err := ApplyIdentityHints(current, desired, hints, &options)
	if err != nil {
		return Resolution{}, err
	}
	result, err := graphplan.Build(current, desired, protocol.Answers{}, options)
	if err != nil {
		return Resolution{}, err
	}
	resolution := Resolution{Result: result, Answers: protocol.Answers{
		CurrentFingerprint: result.CurrentFingerprint, DesiredFingerprint: result.DesiredFingerprint,
	}}
	return resolution.Continue(current, desired, hints, identityUsed, options)
}

// Continue resolves hints from a fresh plan or one with answers carried
// across a restack. Only explore later choices consistent with those answers.
func (r Resolution) Continue(current, desired *pgschema.Snapshot, hints []protocol.Hint, used map[int]bool, options graphplan.Options) (Resolution, error) {
	for iteration := 0; r.Result.Status == protocol.NeedsInput; iteration++ {
		if iteration > len(hints)*2+1 {
			return Resolution{}, fmt.Errorf("semantic hint planning did not converge")
		}
		r.Questions = protocol.MergeQuestions(r.Questions, r.Result.Questions)
		matched, err := MatchQuestions(r.Result.Questions, hints, current, desired)
		if err != nil {
			return Resolution{}, err
		}
		if len(matched.Answers) == 0 {
			r.Deferred, err = classifyDeferredHints(current, desired, hints, used, r.Answers, options)
			if err != nil {
				return Resolution{}, err
			}
			break
		}
		for index := range matched.Used {
			used[index] = true
		}
		r.Answers.Answers = append(r.Answers.Answers, matched.Answers...)
		r.Result, err = graphplan.Build(current, desired, r.Answers, options)
		if err != nil {
			return Resolution{}, err
		}
	}
	if r.Result.Status != protocol.NeedsInput {
		if err := rejectUnused(hints, used, current, desired, options); err != nil {
			return Resolution{}, err
		}
	}
	r.Hints = usedHints(hints, used)
	r.Answers = r.Answers.Canonical()
	return r, nil
}

func classifyDeferredHints(current, desired *pgschema.Snapshot, hints []protocol.Hint, used map[int]bool, answers protocol.Answers, options graphplan.Options) ([]protocol.Hint, error) {
	var deferred []protocol.Hint
	var impossible []string
	for index, hint := range hints {
		if used[index] {
			continue
		}
		reachable, err := hintReachable(current, desired, hint, answers, options)
		if err != nil {
			return nil, err
		}
		if reachable {
			deferred = append(deferred, hint)
			continue
		}
		// A workspace plan keeps surplus objects: there the index is not
		// dropped, so a hint for it is not answered by the plan.
		if !options.PreserveSurplus && Unneeded(hint, current, desired) {
			continue
		}
		key, _ := hint.CanonicalKey()
		impossible = append(impossible, key)
	}
	if len(impossible) > 0 {
		sort.Strings(impossible)
		return nil, fmt.Errorf("unused semantic hints: %s", strings.Join(impossible, ", "))
	}
	deferred, _ = protocol.CanonicalHints(deferred)
	return deferred, nil
}

// hintReachable explores dependency-ordered public choices without accepting
// any of them. It is used only to distinguish a valid later hint from an
// impossible one; deferred hints are not added to the answer receipt.
func hintReachable(current, desired *pgschema.Snapshot, target protocol.Hint, answers protocol.Answers, options graphplan.Options) (bool, error) {
	queue := []protocol.Answers{answers}
	seen := make(map[string]bool)
	for len(queue) > 0 {
		if len(seen) > 1024 {
			return false, fmt.Errorf("semantic hint reachability exceeded 1024 decision states")
		}
		currentState := queue[0]
		queue = queue[1:]
		keyBytes, _ := json.Marshal(currentState.Canonical().Answers)
		key := string(keyBytes)
		if seen[key] {
			continue
		}
		seen[key] = true
		plan, err := graphplan.Build(current, desired, currentState, options)
		if err != nil {
			return false, err
		}
		if plan.Status != protocol.NeedsInput {
			continue
		}
		matched, err := MatchQuestions(plan.Questions, []protocol.Hint{target}, current, desired)
		if err != nil {
			return false, err
		}
		if len(matched.Answers) > 0 {
			return true, nil
		}
		for _, question := range plan.Questions {
			choices, err := choicesForQuestion(question, current, desired)
			if err != nil {
				return false, err
			}
			for i, choice := range choices {
				answer := answerForChoice(question, question.Choices[i], choice.Hint)
				// Two hypothetical renames cannot share a destination. Other
				// branches may still reach the requested hint.
				if choice.Hint.Kind == "rename" && slices.ContainsFunc(currentState.Answers, func(previous protocol.Answer) bool {
					return previous.Kind == answer.Kind && previous.Value == answer.Value
				}) {
					continue
				}
				next := currentState
				next.Answers = append(slices.Clone(currentState.Answers), answer)
				queue = append(queue, next)
			}
		}
	}
	return false, nil
}

// ApplyIdentityHints validates the source and desired endpoints of explicit
// identity assertions before they influence graph rename candidacy. It returns
// the consumed hint indices so every accepted assertion remains receipted and
// unused assertions still fail planning.
func ApplyIdentityHints(current, desired *pgschema.Snapshot, hints []protocol.Hint, options *graphplan.Options) (map[int]bool, error) {
	used := make(map[int]bool)
	for index, hint := range hints {
		if hint.Kind == "rename" && hint.Object == "column" {
			from := pgschema.Column{Table: pgschema.Table{Schema: hint.From[0], Name: hint.From[1]}.ObjectID(), Name: hint.From[2]}.ObjectID()
			to := pgschema.Column{Table: pgschema.Table{Schema: hint.To[0], Name: hint.To[1]}.ObjectID(), Name: hint.To[2]}.ObjectID()
			fromObject, fromOK := current.Object(from)
			toObject, toOK := desired.Object(to)
			fromColumn, fromIsColumn := fromObject.(pgschema.Column)
			toColumn, toIsColumn := toObject.(pgschema.Column)
			if !fromOK || !fromIsColumn {
				return nil, fmt.Errorf("column rename hint %d source %s is absent from the current schema", index+1, from)
			}
			if !toOK || !toIsColumn {
				return nil, fmt.Errorf("column rename hint %d target %s is absent from the desired schema", index+1, to)
			}
			if fromColumn.Table != toColumn.Table {
				// Cross-table movement is not column identity. Leave the hint for
				// ordinary matching so it is rejected as unused rather than
				// silently broadening rename candidacy.
				continue
			}
			if fromColumn.Type == toColumn.Type {
				// Same-type rename discovery already has a conservative structural
				// candidate path. Do not change its hint consumption or question
				// behavior merely because this pre-candidacy hook exists.
				continue
			}
			options.IdentityHints = append(options.IdentityHints, hint)
			used[index] = true
			continue
		}
		if hint.Kind != "identity" {
			continue
		}
		if hint.Object != "table" {
			return nil, fmt.Errorf("identity hint %d has unsupported object %q", index+1, hint.Object)
		}
		from := pgschema.Table{Schema: hint.From[0], Name: hint.From[1]}.ObjectID()
		to := pgschema.Table{Schema: hint.To[0], Name: hint.To[1]}.ObjectID()
		if _, ok := current.Object(from); !ok {
			return nil, fmt.Errorf("identity hint %d source %s is absent from the current schema", index+1, from)
		}
		if _, ok := desired.Object(to); !ok {
			return nil, fmt.Errorf("identity hint %d target %s is absent from the desired schema", index+1, to)
		}
		options.IdentityHints = append(options.IdentityHints, hint)
		used[index] = true
	}
	return used, nil
}

// Unneeded reports whether a drop hint names an index that the plan removes
// without a decision because it enforces nothing. Earlier versions asked for
// these hints, so a caller that still supplies one gets the same plan and no
// error. The hint is not written to the bundle.
func Unneeded(hint protocol.Hint, current, desired *pgschema.Snapshot) bool {
	if hint.Kind != "drop" || hint.Object != string(pgschema.KindIndex) || len(hint.Name) != 3 {
		return false
	}
	id := pgschema.ID{Kind: pgschema.KindIndex, Schema: hint.Name[0], Name: hint.Name[1], Part: hint.Name[2]}
	return graphplan.DropNeedsNoDecision(id, current, desired)
}

func rejectUnused(hints []protocol.Hint, used map[int]bool, current, desired *pgschema.Snapshot, options graphplan.Options) error {
	var unused []string
	for index, hint := range hints {
		if used[index] || !options.PreserveSurplus && Unneeded(hint, current, desired) {
			continue
		}
		key, _ := hint.CanonicalKey()
		unused = append(unused, key)
	}
	if len(unused) == 0 {
		return nil
	}
	sort.Strings(unused)
	return fmt.Errorf("unused semantic hints: %s", strings.Join(unused, ", "))
}

func usedHints(hints []protocol.Hint, used map[int]bool) []protocol.Hint {
	result := make([]protocol.Hint, 0, len(used))
	for index, hint := range hints {
		if used[index] {
			result = append(result, hint)
		}
	}
	result, _ = protocol.CanonicalHints(result)
	return result
}
