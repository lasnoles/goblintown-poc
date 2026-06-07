// Package durable is the thin internal wrapper over the durable-execution engine.
//
// CRITICAL ARCHITECTURE RULE: lane code imports THIS package, never DBOS (or any
// engine) directly. The durable asset is the lane's own data model; the engine is
// merely a writer to it. This wrapper is the single boundary where the engine is
// pinned, which means:
//
//   - A bad engine upgrade can break exactly one file, not the lane.
//   - The pre-committed fallback (a hand-rolled FSM on the same Postgres tables,
//     using SELECT ... FOR UPDATE SKIP LOCKED + OCC on state_version) implements
//     this SAME interface. Swapping engines is a driver swap, not a rewrite.
//
// See docs/hk-fps-lane-architecture.md §1 (SDK-maturity mitigation) and §7.
package durable

import (
	"context"
	"time"

	"github.com/goblinetown/payment-engine/kernel"
)

// Engine identifies which driver backs the runtime (for audit + ops).
type Engine string

const (
	EngineDBOS Engine = "dbos" // primary
	EngineFSM  Engine = "fsm"  // pre-committed hand-rolled fallback, same tables
)

// Tx is a handle to the lane Postgres transaction a step runs in. It is what
// makes exactly-once real: a money posting (kernel.Ledger) and the step's
// durable completion record commit together or not at all. Steps receive it and
// pass it to ledger calls so both writes share one commit.
//
// The concrete type is engine-specific (a *sql.Tx under the hood for both DBOS
// and FSM drivers); lane code treats it as opaque and hands it to kernel calls.
//
// It embeds kernel.Tx, so a step's tx can be passed straight to a ledger posting
// (kernel.Ledger.Reserve/Finalize/Release/Credit) and commit atomically with the
// step-completion record — the exactly-once money boundary (R-OUT-5).
type Tx interface {
	kernel.Tx
	// EnqueueWorkflow durably schedules a child/sibling workflow IN THE SAME
	// transaction (transactional enqueue — no cross-datastore dual-write). This
	// is the atomic accept→credit handoff for the inward flow (§5).
	EnqueueWorkflow(name string, workflowID string, input []byte) error
}

// StepFunc is one unit of durable work. It MUST be idempotent: the runtime may
// re-invoke it after a crash. The Tx scopes its DB writes so they commit with the
// step-completion record.
type StepFunc func(ctx context.Context, tx Tx) ([]byte, error)

// RetryPolicy governs step re-execution on transient error. Money-moving steps
// (finalize/release/credit) use MaxAttempts=0 (retry forever) + alerting; pre-money
// steps fail clean after a bounded number of attempts.
type RetryPolicy struct {
	MaxAttempts int           // 0 == retry until success (money-moving steps)
	Base        time.Duration // initial backoff
	Max         time.Duration // backoff ceiling
}

var (
	// RetryUntilSuccess is for steps that have already moved (or must move) money.
	RetryUntilSuccess = RetryPolicy{MaxAttempts: 0, Base: 100 * time.Millisecond, Max: 30 * time.Second}
	// RetryTransient is for pre-money idempotent calls that may fail clean.
	RetryTransient = RetryPolicy{MaxAttempts: 6, Base: 50 * time.Millisecond, Max: 5 * time.Second}
	// NoRetry is for business-fatal validation (a decline is not an error).
	NoRetry = RetryPolicy{MaxAttempts: 1}
)

// Runtime is the durable-execution contract the lane depends on. BOTH the DBOS
// driver and the FSM-fallback driver implement this exact interface.
type Runtime interface {
	Engine() Engine

	// Register a workflow definition under a name (called at startup).
	Register(name string, fn WorkflowFunc)

	// Start durably begins a workflow. workflowID is the idempotency key for the
	// whole workflow: starting twice with the same id attaches to the existing run
	// (this is how outward client-retry and inward UETR dedup get exactly-once for
	// free). Returns immediately; the workflow runs in a worker.
	Start(ctx context.Context, name string, workflowID string, input []byte) error

	// Send delivers a durable signal to a waiting workflow (e.g. an out-of-band
	// pacs.002 arriving at ingress is forwarded to the parked outward workflow).
	Send(ctx context.Context, workflowID string, topic string, payload []byte) error
}

// WorkflowCtx is handed to a workflow body. It exposes the durable primitives a
// payment flow needs: steps, timers, and awaiting external signals. Everything
// here is crash-durable — after a process restart, the workflow resumes at the
// next un-completed primitive.
type WorkflowCtx interface {
	context.Context

	// Step runs fn durably with the given retry policy, recording its completion
	// (and any DB writes via Tx) atomically. On replay, a completed step returns
	// its recorded output without re-running.
	Step(name string, p RetryPolicy, fn StepFunc) ([]byte, error)

	// Sleep is a durable timer that survives restarts (outward clearing-await
	// deadline, INDETERMINATE re-query backoff).
	Sleep(name string, d time.Duration) error

	// Recv waits (durably, up to timeout) for a Send on topic. Returns
	// (payload, received). received=false means the timeout fired — for outward
	// this means INDETERMINATE, NOT rejection (§4).
	Recv(topic string, timeout time.Duration) (payload []byte, received bool, err error)

	// WorkflowID is the durable id (== pmtId or uetr).
	WorkflowID() string
	// Input is the bytes passed to Start.
	Input() []byte
}

// WorkflowFunc is a durable workflow body. It MUST be deterministic with respect
// to the durable primitives (all non-determinism — clock, IO, randomness — goes
// through Step). The returned bytes are the workflow's recorded result.
type WorkflowFunc func(wctx WorkflowCtx) ([]byte, error)
