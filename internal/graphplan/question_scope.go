package graphplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/jokull/onwardpg/internal/protocol"
	"github.com/jokull/onwardpg/pgschema"
)

type scopedQuestionObject struct {
	ID           string          `json:"id"`
	Definition   pgschema.Object `json:"definition"`
	Dependencies []string        `json:"dependencies,omitempty"`
}

// Protocol keys join identifiers with colons. Never let a single answer
// authorize changes to distinct objects sharing the same key.
func validateDecisionKeys(current, desired *pgschema.Snapshot, keys ...string) error {
	for _, key := range keys {
		before, after := current.IDsForKey(key), desired.IDsForKey(key)
		if len(before) > 1 || len(after) > 1 || len(before) == 1 && len(after) == 1 && before[0] != after[0] {
			return fmt.Errorf("ambiguous decision key %q identifies multiple PostgreSQL objects", key)
		}
	}
	return nil
}

func questionScopeFingerprint(question protocol.Question, current, desired *pgschema.Snapshot) string {
	currentExcluded, desiredExcluded := renameTableScopeExclusions(question, current, desired)
	document := struct {
		Kind           string                 `json:"kind"`
		Key            string                 `json:"key"`
		Choices        []string               `json:"choices"`
		AllowsFreeform bool                   `json:"allows_freeform"`
		ScopeObjects   []string               `json:"scope_objects,omitempty"`
		Current        []scopedQuestionObject `json:"current"`
		Desired        []scopedQuestionObject `json:"desired"`
	}{
		Kind: question.Kind, Key: question.Key, Choices: append([]string(nil), question.Choices...),
		AllowsFreeform: question.AllowsFreeform, ScopeObjects: append([]string(nil), question.ScopeObjects...),
		Current: questionScopeObjects(current, question, currentExcluded),
		Desired: questionScopeObjects(desired, question, desiredExcluded),
	}
	if len(document.Current) == 0 && len(document.Desired) == 0 {
		return ""
	}
	data, err := json.Marshal(document)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func questionScopeObjects(snapshot *pgschema.Snapshot, question protocol.Question, excluded map[pgschema.ID]bool) []scopedQuestionObject {
	selected := make(map[pgschema.ID]bool)
	for _, key := range slices.Concat([]string{question.Key}, question.Choices, question.ScopeObjects) {
		for _, id := range snapshot.IDsForKey(key) {
			if !excluded[id] {
				selected[id] = true
			}
		}
	}

	// Collect dependents first. Following dependencies back out to siblings
	// through a shared schema would invalidate unrelated decisions.
	includeClosure(selected, excluded, snapshot.Dependents)
	includeClosure(selected, excluded, snapshot.Dependencies)

	ids := slices.Collect(maps.Keys(selected))
	pgschema.SortIDs(ids)
	objects := make([]scopedQuestionObject, 0, len(ids))
	for _, id := range ids {
		object, _ := snapshot.Object(id)
		// PostgreSQL appends new columns physically. Position can therefore
		// change for a participating column when an unrelated accepted column
		// lands ahead of it in declarative DDL; that does not change the product
		// identity, conversion, cleanup, or enforcement decision being scoped.
		if column, ok := object.(pgschema.Column); ok {
			column.Position = 0
			object = column
		}
		dependencies := snapshot.Dependencies(id)
		dependencyNames := make([]string, 0, len(dependencies))
		for _, dependency := range dependencies {
			if selected[dependency] {
				dependencyNames = append(dependencyNames, dependency.String())
			}
		}
		objects = append(objects, scopedQuestionObject{ID: id.String(), Definition: object, Dependencies: dependencyNames})
	}
	return objects
}

// A new child on the desired side is an independent structural edit, not
// evidence that an otherwise credible table identity changed. Excluding only
// unpaired direct children keeps a rename receipt stable while a feature adds
// a column; modifications to children present on both sides still invalidate
// the receipt.
func renameTableScopeExclusions(question protocol.Question, current, desired *pgschema.Snapshot) (map[pgschema.ID]bool, map[pgschema.ID]bool) {
	// With one candidate plus "create", new-only columns can be excluded from
	// the rename receipt. Multiple candidates must retain their full closures
	// because each candidate can differ independently.
	if question.Kind != "rename_table" || len(question.Choices) != 2 {
		return nil, nil
	}
	fromObject, fromExists := objectByString(current, question.Key)
	toObject, toExists := objectByString(desired, question.Choices[0])
	from, fromOK := fromObject.(pgschema.Table)
	to, toOK := toObject.(pgschema.Table)
	if !fromExists || !toExists || !fromOK || !toOK {
		return nil, nil
	}
	currentExcluded, desiredExcluded := make(map[pgschema.ID]bool), make(map[pgschema.ID]bool)
	fromChildren, toChildren := tableChildren(current, from.ObjectID()), tableChildren(desired, to.ObjectID())
	for key, child := range fromChildren {
		if _, exists := toChildren[key]; !exists {
			currentExcluded[child.ObjectID()] = true
		}
	}
	for key, child := range toChildren {
		if _, exists := fromChildren[key]; !exists {
			desiredExcluded[child.ObjectID()] = true
		}
	}
	return currentExcluded, desiredExcluded
}

func objectByString(snapshot *pgschema.Snapshot, value string) (pgschema.Object, bool) {
	ids := snapshot.IDsForKey(value)
	if len(ids) != 1 {
		return nil, false
	}
	return snapshot.Object(ids[0])
}

func includeClosure(selected, excluded map[pgschema.ID]bool, neighbors func(pgschema.ID) []pgschema.ID) {
	queue := slices.Collect(maps.Keys(selected))
	for i := 0; i < len(queue); i++ {
		for _, id := range neighbors(queue[i]) {
			if selected[id] || excluded[id] {
				continue
			}
			selected[id] = true
			queue = append(queue, id)
		}
	}
}
