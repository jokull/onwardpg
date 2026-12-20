package graphplan

import (
	"fmt"
	"slices"
	"sort"

	"github.com/jokull/onwardpg/internal/change"
	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

// Each object family proves its own candidates. They all use the same
// one-to-one rule when an answer selects a target.
type renameResolver struct {
	answers            *protocol.Resolver
	currentFingerprint string
	desiredFingerprint string
	preserveSurplus    bool
	pending            []protocol.Question
}

type renameOutcome int

const (
	renameUnresolved renameOutcome = iota + 1
	renameConfirmed
	renameDeclined
)

func (r *renameResolver) choose(from pgschema.ID, candidates []change.Change, consumed map[pgschema.ID]bool) (change.Change, renameOutcome, error) {
	if len(candidates) == 0 {
		return change.Change{}, renameDeclined, nil
	}
	kind := from.Kind
	if kind == pgschema.KindMatView {
		kind = pgschema.KindView
	}
	key := from.String()
	choices := make([]string, 0, len(candidates)+1)
	for _, candidate := range candidates {
		choices = append(choices, candidate.ID.String())
	}
	sort.Strings(choices)
	fallback := "create"
	message := "Was " + key + " renamed to " + choices[0] + "?"
	switch kind {
	case pgschema.KindColumn, pgschema.KindTable:
		message = "Which desired " + string(kind) + ", if any, is the new identity of " + key + "?"
		if r.preserveSurplus {
			fallback = "preserve"
		}
	case pgschema.KindRoutine:
		message += " Routine names are application contracts; confirm explicitly."
	}
	questionKind := "rename_" + string(kind)
	question := protocol.Question{
		ID: questionKind + ":" + key, Kind: questionKind, Key: key,
		Message: message, Choices: append(choices, fallback),
		CurrentFingerprint: r.currentFingerprint, DesiredFingerprint: r.desiredFingerprint,
	}
	answer, found, err := r.answers.Resolve(question)
	if err != nil {
		return change.Change{}, 0, err
	}
	if !found {
		r.pending = append(r.pending, question)
		return change.Change{}, renameUnresolved, nil
	}
	if answer == fallback {
		return change.Change{}, renameDeclined, nil
	}
	for _, candidate := range candidates {
		if candidate.ID.String() != answer {
			continue
		}
		if consumed[candidate.ID] {
			return change.Change{}, 0, fmt.Errorf("desired %s %s was selected as more than one rename target", kind, candidate.ID)
		}
		return candidate, renameConfirmed, nil
	}
	return change.Change{}, 0, fmt.Errorf("resolved %s rename candidate %q is unavailable", kind, answer)
}

func renameEndpoints(changes []change.Change, kinds ...pgschema.Kind) (drops, creates []change.Change) {
	for _, item := range changes {
		if !slices.Contains(kinds, item.ID.Kind) {
			continue
		}
		switch item.Kind {
		case change.Drop:
			drops = append(drops, item)
		case change.Create:
			creates = append(creates, item)
		}
	}
	return drops, creates
}

// The planner owns the change list. Consumed IDs can include retained
// dependents, so their count isn't the number of changes to remove.
func unconsumedChanges(changes []change.Change, consumed map[pgschema.ID]bool) []change.Change {
	if len(consumed) == 0 {
		return changes
	}
	return slices.DeleteFunc(changes, func(item change.Change) bool { return consumed[item.ID] })
}
