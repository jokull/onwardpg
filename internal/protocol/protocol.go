// Package protocol is the stable JSON contract between onwardpg and an agent.
package protocol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

const (
	PhaseExpand   = "expand"
	PhaseContract = "contract"
)

func ValidPhase(phase string) bool {
	return phase == PhaseExpand || phase == PhaseContract
}

type Status string

const (
	Planned       Status = "planned"
	NeedsInput    Status = "needs_input"
	NeedsSQLEdits Status = "needs_sql_edits"
	Unsupported   Status = "unsupported"
)

type Result struct {
	CurrentFingerprint string      `json:"current_fingerprint,omitempty"`
	DesiredFingerprint string      `json:"desired_fingerprint,omitempty"`
	Status             Status      `json:"status"`
	Statements         []Statement `json:"statements,omitempty"`
	Batches            []Batch     `json:"batches,omitempty"`
	// ContractGates are typed preconditions for contract restoration. They are
	// separate from hazards: a hazard explains risk, while a gate is a
	// fingerprinted condition that must be satisfied before referenced contract
	// work is considered ready.
	ContractGates   []ContractGate   `json:"contract_gates,omitempty"`
	Reconciliations []Reconciliation `json:"reconciliations,omitempty"`
	// Operations are receipted, repeatable work dependencies which are not
	// executable phase batches. A deployment runner may drive them separately,
	// then use their read-only completion gate before contract.
	Operations []Operation `json:"operations,omitempty"`
	Questions  []Question  `json:"questions,omitempty"`
	// Analysis records planner reasoning that did not become a decision. It is
	// machine-readable evidence for an agent deciding whether to add an
	// explicit upstream identity assertion; it never changes plan semantics.
	Analysis []DecisionAnalysis `json:"analysis,omitempty"`
	// Guidance is non-executable planning help for a result which cannot safely
	// become this feature's migration bundle. It is deliberately separate from
	// Statements so an unsupported split-plan boundary cannot be mistaken for
	// SQL that converges to the requested final schema in one deployment.
	Guidance []Guidance `json:"guidance,omitempty"`
	Ignored  []string   `json:"ignored,omitempty"`
	// Preserved names catalog objects intentionally left in place by a
	// workspace-compatible plan. They are not ignored: they are observed
	// surplus state and must remain visible to the caller.
	Preserved []string `json:"preserved,omitempty"`
	// Compatibility records known catalog differences deliberately tolerated by
	// semantic planning. They are neither ignored nor hidden: for example, a
	// caller-owned development database may retain surplus state, and PostgreSQL
	// may append a new column at a different physical ordinal than declarative
	// source layout.
	Compatibility []string `json:"workspace_compatibility,omitempty"`
	Unsupported   []string `json:"unsupported,omitempty"`
}

// DecisionAnalysis explains a credible candidate that the planner rejected
// before it could become a normal question.
type DecisionAnalysis struct {
	Kind    string `json:"kind"`
	From    string `json:"from"`
	To      string `json:"to"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

// Guidance describes a bounded follow-up shape without authorizing or
// scheduling it. Steps may contain SQL scaffolds and comments, but are never
// batched, rendered into a bundle, or executed by verification.
type Guidance struct {
	Kind    string         `json:"kind"`
	Key     string         `json:"key"`
	Summary string         `json:"summary"`
	Steps   []GuidanceStep `json:"steps"`
}

type GuidanceStep struct {
	Stage string `json:"stage"`
	SQL   string `json:"sql"`
}

type Statement struct {
	// ID is a deterministic identity derived from the complete generated
	// statement contract. Bundle amendments bind to this value rather than a
	// fragile array position.
	ID      string   `json:"id,omitempty"`
	SQL     string   `json:"sql"`
	Safety  string   `json:"safety"`
	Hazards []string `json:"hazards,omitempty"`
	// RequiresGates names ContractGate IDs which authorize this statement's
	// contract transition. Gate order is not semantic and is normalized for
	// stable statement identity.
	RequiresGates []string `json:"requires_gates,omitempty"`
	// TransitionID groups generated fence, cleanup, assertion, and restoration
	// statements for one enforcement transition.
	TransitionID string `json:"transition_id,omitempty"`
	// ContractDisposition records why a contract enforcement statement is
	// executable: gated restoration, catalog-proven invariant, or write fence.
	ContractDisposition string `json:"contract_disposition,omitempty"`
	// Phase places work on one side of exactly one application deployment.
	// "expand" must be safe for the currently running code; "contract" runs
	// only after pre-deployment instances and write paths have drained.
	Phase string `json:"phase"`
	// Timeouts are review guidance for the eventual executor. onwardpg never
	// applies them or any migration SQL to a caller database.
	StatementTimeoutMS int64 `json:"statement_timeout_ms,omitempty"`
	LockTimeoutMS      int64 `json:"lock_timeout_ms,omitempty"`
	// NonTransactional is planner metadata used when forming executable
	// batches. It is intentionally not part of the public statement JSON: the
	// batch is the execution boundary exposed by the protocol.
	NonTransactional bool `json:"-"`
	// BatchBoundaryBefore prevents adjacent transactional statements from being
	// coalesced when committing the preceding short lock-holding operation is
	// part of the safety contract. Like NonTransactional, the resulting Batch
	// is the public execution boundary.
	BatchBoundaryBefore bool `json:"-"`
	// Manual is present only for operator-authored work. onwardpg records it
	// verbatim instead of inventing a data transformation from schema state.
	Manual *ManualWork `json:"manual,omitempty"`
}

// StableStatementID returns a content-derived identity for a statement. The
// ID deliberately excludes Statement.ID itself and normalizes hazard order so
// equivalent planner metadata does not change identity through insertion
// order alone. Callers disambiguate identical repeated statements with a
// deterministic occurrence suffix.
func StableStatementID(statement Statement) string {
	hazards := append([]string(nil), statement.Hazards...)
	sort.Strings(hazards)
	canonical := struct {
		SQL                 string      `json:"sql"`
		Safety              string      `json:"safety"`
		Hazards             []string    `json:"hazards,omitempty"`
		RequiresGates       []string    `json:"requires_gates,omitempty"`
		TransitionID        string      `json:"transition_id,omitempty"`
		ContractDisposition string      `json:"contract_disposition,omitempty"`
		Phase               string      `json:"phase"`
		NonTransactional    bool        `json:"non_transactional"`
		BatchBoundaryBefore bool        `json:"batch_boundary_before"`
		StatementTimeoutMS  int64       `json:"statement_timeout_ms,omitempty"`
		LockTimeoutMS       int64       `json:"lock_timeout_ms,omitempty"`
		Manual              *ManualWork `json:"manual,omitempty"`
	}{
		SQL: statement.SQL, Safety: statement.Safety, Hazards: hazards,
		RequiresGates: append([]string(nil), statement.RequiresGates...),
		TransitionID:  statement.TransitionID, ContractDisposition: statement.ContractDisposition,
		Phase: statement.Phase, NonTransactional: statement.NonTransactional,
		BatchBoundaryBefore: statement.BatchBoundaryBefore,
		StatementTimeoutMS:  statement.StatementTimeoutMS, LockTimeoutMS: statement.LockTimeoutMS,
		Manual: statement.Manual,
	}
	sort.Strings(canonical.RequiresGates)
	data, err := json.Marshal(canonical)
	if err != nil {
		// The canonical contract contains only JSON-native values. Keep the
		// function total while making an impossible encoding failure distinct.
		data = []byte(fmt.Sprintf("unencodable:%#v", canonical))
	}
	sum := sha256.Sum256(data)
	return "stmt-sha256-" + hex.EncodeToString(sum[:])
}

// ContractGate is a machine-readable precondition for contract work. BooleanSQL
// is a read-only query returning exactly one boolean row. External gates leave
// it empty and name the evidence cohorts the deployment-aware caller must
// supply.
type ContractGate struct {
	ID               string   `json:"id"`
	Kind             string   `json:"kind"`
	ScopeFingerprint string   `json:"scope_fingerprint"`
	Reason           string   `json:"reason"`
	BooleanSQL       string   `json:"boolean_sql,omitempty"`
	RequiredEvidence []string `json:"required_evidence,omitempty"`
}

// Reconciliation records how a potentially dirty overlap will be brought back
// to the desired invariant. The operator-authored work remains verbatim and
// fingerprint-bound through the answer receipt.
type Reconciliation struct {
	TransitionID string      `json:"transition_id"`
	Strategy     string      `json:"strategy"`
	Work         *ManualWork `json:"work,omitempty"`
	GateIDs      []string    `json:"gate_ids"`
}

// ManualWork is a fingerprint-bound, operator-authored migration contract.
// Statements are deliberately not parsed or rewritten: their correctness is
// owned by the reviewer who supplied them. VerificationSQL gives an agent a
// concrete postcondition to run before it proceeds to a contract phase.
type ManualWork struct {
	Summary string `json:"summary"`
	// ExecutionMode distinguishes one-shot phase SQL from separately driven
	// operations. Legacy transactional/non_transactional spellings are accepted
	// at the answer boundary and normalized before they enter a plan receipt.
	ExecutionMode    string   `json:"execution_mode"`
	Statements       []string `json:"statements"`
	VerificationSQL  []string `json:"verification_sql,omitempty"`
	ProgressKey      string   `json:"progress_key,omitempty"`
	IdempotencyNotes string   `json:"idempotency_notes,omitempty"`
	RequiredEvidence []string `json:"required_evidence,omitempty"`
}

const (
	ManualTransactionalOnce    = "transactional_once"
	ManualNontransactionalOnce = "nontransactional_once"
	ManualOperatorBatched      = "operator_batched"
	ManualExternalAttestation  = "external_attestation"
)

// Operation is work inside an expand/contract timing contract without being a
// third schema phase. The artifact is deliberately runner-neutral: onwardpg
// receipts the bounded template, cursor contract, idempotency claim and final
// Boolean proof, but never loops against production itself.
type Operation struct {
	ID                string   `json:"id"`
	TransitionID      string   `json:"transition_id"`
	Timing            string   `json:"timing"`
	ExecutionMode     string   `json:"execution_mode"`
	Summary           string   `json:"summary"`
	BatchTemplate     []string `json:"batch_template,omitempty"`
	ProgressKey       string   `json:"progress_key,omitempty"`
	CompletionSQL     string   `json:"completion_sql,omitempty"`
	IdempotencyNotes  string   `json:"idempotency_notes,omitempty"`
	RequiredEvidence  []string `json:"required_evidence,omitempty"`
	CompletionGateIDs []string `json:"completion_gate_ids,omitempty"`
}

type Batch struct {
	ID            string      `json:"id"`
	Phase         string      `json:"phase"`
	Transactional bool        `json:"transactional"`
	Statements    []Statement `json:"statements"`
}

type Question struct {
	ID             string   `json:"id"`
	Kind           string   `json:"kind"`
	Message        string   `json:"message"`
	Key            string   `json:"key"`
	Choices        []string `json:"choices"`
	AllowsFreeform bool     `json:"allows_freeform,omitempty"`
	// ScopeObjects names additional current/desired objects whose dependency
	// closures bind the decision even when they are not themselves a user-facing
	// choice (for example a cross-name constraint transition).
	ScopeObjects       []string `json:"scope_objects,omitempty"`
	CurrentFingerprint string   `json:"current_fingerprint,omitempty"`
	DesiredFingerprint string   `json:"desired_fingerprint,omitempty"`
	// ScopeFingerprint commits to the participating current/desired objects and
	// their relevant dependency closure. It allows an unchanged decision to be
	// carried across unrelated schema drift without trusting only kind/key text.
	ScopeFingerprint string `json:"scope_fingerprint,omitempty"`
}

func (q Question) IsManual() bool {
	switch q.Kind {
	case "refresh_materialized_view", "partition_reconfiguration", "backfill_not_null", "rename_compatibility_bridge", "rename_backfill", "reconcile_contract_sql":
		return true
	default:
		return false
	}
}

func (q Question) accepts(value string) bool {
	return q.AllowsFreeform || len(q.Choices) == 0 || slices.Contains(q.Choices, value)
}

type Answers struct {
	CurrentFingerprint string   `json:"current_fingerprint,omitempty"`
	DesiredFingerprint string   `json:"desired_fingerprint,omitempty"`
	Answers            []Answer `json:"answers"`
}

type Answer struct {
	Kind                string      `json:"kind"`
	Key                 string      `json:"key"`
	Value               string      `json:"value"`
	QuestionFingerprint string      `json:"question_fingerprint,omitempty"`
	Manual              *ManualWork `json:"manual,omitempty"`
}

// Canonical returns a copy with the answers sorted by question id
// (kind:key). Answer order carries no meaning, so a receipt written in this
// order depends only on the answer set, not on the order the questions were
// answered in.
func (a Answers) Canonical() Answers {
	result := a
	if a.Answers != nil {
		result.Answers = make([]Answer, len(a.Answers))
		copy(result.Answers, a.Answers)
	}
	sort.SliceStable(result.Answers, func(i, j int) bool {
		return result.Answers[i].Kind+":"+result.Answers[i].Key < result.Answers[j].Kind+":"+result.Answers[j].Key
	})
	return result
}

// Resolver validates and consumes a fingerprint-bound answer document. It is
// the only answer-consumption path so stale and unused intent cannot be
// ignored.
type Resolver struct {
	answers map[string]Answer
	used    map[string]bool
}

func (a Answers) Resolver(currentFingerprint, desiredFingerprint string) (*Resolver, error) {
	if a.CurrentFingerprint != currentFingerprint || a.DesiredFingerprint != desiredFingerprint {
		return nil, fmt.Errorf("answer fingerprints are stale: current=%q desired=%q", a.CurrentFingerprint, a.DesiredFingerprint)
	}
	resolver := &Resolver{answers: make(map[string]Answer, len(a.Answers)), used: make(map[string]bool)}
	for _, answer := range a.Answers {
		if answer.Kind == "" || answer.Key == "" || answer.Value == "" {
			return nil, fmt.Errorf("answer kind, key and value are required")
		}
		id := answer.Kind + ":" + answer.Key
		if existing, exists := resolver.answers[id]; exists {
			if existing.Value != answer.Value {
				return nil, fmt.Errorf("contradictory answers for %s", id)
			}
			return nil, fmt.Errorf("duplicate answer for %s", id)
		}
		resolver.answers[id] = answer
	}
	return resolver, nil
}

func (r *Resolver) Resolve(question Question) (string, bool, error) {
	id := question.Kind + ":" + question.Key
	answer, exists := r.answers[id]
	if !exists {
		return "", false, nil
	}
	if question.ScopeFingerprint != "" && answer.QuestionFingerprint != question.ScopeFingerprint {
		return "", false, fmt.Errorf("answer %s question fingerprint is stale: got %q want %q", id, answer.QuestionFingerprint, question.ScopeFingerprint)
	}
	if answer.Manual != nil {
		return "", false, fmt.Errorf("answer %s includes manual work but this question does not accept it", id)
	}
	if !question.accepts(answer.Value) {
		return "", false, fmt.Errorf("answer %s has invalid value %q", id, answer.Value)
	}
	r.used[id] = true
	return answer.Value, true, nil
}

// ResolveManual resolves an explicit operator-owned work contract. It keeps
// the answer validation path (including fingerprints and unused-answer
// rejection) identical to other ambiguity answers, while refusing to turn an
// acknowledgement into an incomplete successful plan.
func (r *Resolver) ResolveManual(question Question) (ManualWork, bool, error) {
	id := question.Kind + ":" + question.Key
	answer, exists := r.answers[id]
	if !exists {
		return ManualWork{}, false, nil
	}
	if question.ScopeFingerprint != "" && answer.QuestionFingerprint != question.ScopeFingerprint {
		return ManualWork{}, false, fmt.Errorf("answer %s question fingerprint is stale: got %q want %q", id, answer.QuestionFingerprint, question.ScopeFingerprint)
	}
	work, err := answer.manualWork()
	if err != nil {
		return ManualWork{}, false, err
	}
	r.used[id] = true
	return work, true, nil
}

func (answer Answer) manualWork() (ManualWork, error) {
	id := answer.Kind + ":" + answer.Key
	if answer.Value != "provided" || answer.Manual == nil {
		return ManualWork{}, fmt.Errorf("manual answer %s must use value %q and include manual work", id, "provided")
	}
	work := *answer.Manual
	switch work.ExecutionMode {
	case "transactional":
		work.ExecutionMode = ManualTransactionalOnce
	case "non_transactional":
		work.ExecutionMode = ManualNontransactionalOnce
	}
	if strings.TrimSpace(work.Summary) == "" {
		return ManualWork{}, fmt.Errorf("manual answer %s requires a summary", id)
	}
	if len(work.Statements) == 0 && work.ExecutionMode != ManualExternalAttestation {
		return ManualWork{}, fmt.Errorf("manual answer %s requires statements", id)
	}
	if strings.ContainsAny(work.Summary, "\r\n") {
		return ManualWork{}, fmt.Errorf("manual answer %s summary must be one line", id)
	}
	if answer.Kind != "rename_backfill" && (work.ExecutionMode == ManualOperatorBatched || work.ExecutionMode == ManualExternalAttestation) {
		return ManualWork{}, fmt.Errorf("manual answer %s requires one-shot SQL, %s is only supported for rename_backfill", id, work.ExecutionMode)
	}
	for _, sql := range work.Statements {
		if strings.TrimSpace(sql) == "" {
			return ManualWork{}, fmt.Errorf("manual answer %s contains an empty SQL entry", id)
		}
	}
	for _, sql := range work.VerificationSQL {
		if strings.TrimSpace(sql) == "" || strings.ContainsAny(sql, "\r\n") {
			return ManualWork{}, fmt.Errorf("manual answer %s verification SQL must be non-empty and one line", id)
		}
	}
	switch work.ExecutionMode {
	case ManualTransactionalOnce, ManualNontransactionalOnce:
		if work.ProgressKey != "" || work.IdempotencyNotes != "" || len(work.RequiredEvidence) > 0 {
			return ManualWork{}, fmt.Errorf("manual answer %s one-shot work cannot include operation-only fields", id)
		}
	case ManualOperatorBatched:
		if strings.TrimSpace(work.ProgressKey) == "" || strings.TrimSpace(work.IdempotencyNotes) == "" || len(work.VerificationSQL) != 1 || len(work.RequiredEvidence) > 0 {
			return ManualWork{}, fmt.Errorf("manual answer %s operator_batched work requires progress_key, idempotency_notes, and exactly one completion query", id)
		}
	case ManualExternalAttestation:
		if len(work.Statements) > 0 || len(work.VerificationSQL) > 0 || work.ProgressKey != "" || work.IdempotencyNotes != "" || len(work.RequiredEvidence) == 0 {
			return ManualWork{}, fmt.Errorf("manual answer %s external_attestation requires evidence categories and no SQL operation fields", id)
		}
		previous := ""
		for _, category := range work.RequiredEvidence {
			if strings.TrimSpace(category) == "" || previous != "" && category <= previous {
				return ManualWork{}, fmt.Errorf("manual answer %s evidence categories must be sorted and unique", id)
			}
			previous = category
		}
	default:
		return ManualWork{}, fmt.Errorf("manual answer %s execution_mode must be transactional_once, nontransactional_once, operator_batched, or external_attestation", id)
	}
	return work, nil
}

func (r *Resolver) ValidateAllUsed() error {
	var unused []string
	for id := range r.answers {
		if !r.used[id] {
			unused = append(unused, id)
		}
	}
	if len(unused) == 0 {
		return nil
	}
	sort.Strings(unused)
	return fmt.Errorf("unused answers: %v", unused)
}
