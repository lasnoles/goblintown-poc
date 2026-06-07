// Package kernel defines the STABLE contracts every payment lane consumes.
//
// These interfaces are the seam between the small, rarely-changing rails kernel
// and the isolated per-country×product lanes. A lane imports these contracts; it
// never forks the kernel. New schemes (UK FPS, SEPA Inst, Pix, ...) implement
// lane logic ON TOP of the same contracts via a scheme profile.
//
// Design rules baked in here:
//   - Every money-moving call carries an idempotency key (exactly-once at the
//     ledger boundary).
//   - The ledger is co-located in the lane's own Postgres so a workflow step and
//     a ledger posting can commit in ONE transaction (see lane/durable.Tx).
//   - Currency is an explicit type; amounts are integer minor units (no floats
//     ever touch money).
package kernel

import (
	"context"
	"errors"
	"time"
)

// ---------------------------------------------------------------------------
// Money primitives — no floating point ever touches a balance.
// ---------------------------------------------------------------------------

// Currency is an ISO 4217 code. The HK-FPS lane restricts to HKD/CNY at the
// lane layer; the kernel stays scheme-agnostic.
type Currency string

const (
	HKD Currency = "HKD"
	CNY Currency = "CNY"
)

// Amount is a value in minor units (cents). HKD/CNY are 2dp, so 4200 == 42.00.
type Amount struct {
	Minor    int64
	Currency Currency
}

// Money errors are sentinel values so lanes can branch on them deterministically.
var (
	ErrInsufficientFunds = errors.New("kernel: insufficient funds")
	ErrAccountNotFound   = errors.New("kernel: account not found")
	ErrAccountNotCredit  = errors.New("kernel: account cannot be credited") // closed/blocked/dormant/ccy-mismatch
	ErrIdempotentReplay  = errors.New("kernel: idempotent replay (prior outcome returned)")
)

// ---------------------------------------------------------------------------
// Ledger — exactly-once double-entry postings.
// ---------------------------------------------------------------------------

// LedgerOp is the common envelope for every money movement. IdempotencyKey makes
// retries safe: a second call with the same key returns the first Receipt.
type LedgerOp struct {
	IdempotencyKey string // e.g. "reserve:<pmtId>", "finalize:<pmtId>", "<uetr>"
	Account        string
	Amount         Amount
	Reference      string // pmtId / uetr for audit trail
}

// Receipt is the durable outcome of a ledger posting.
type Receipt struct {
	PostingID string
	Balance   Amount // resulting available balance for the affected account
	At        time.Time
}

// Tx is an opaque handle to the unit-of-work (a DB transaction) that a ledger
// posting enlists in, so the posting and the durable step-completion record
// commit atomically — no dual-write window. The durable runtime hands this to
// each step; the lane passes it straight to the ledger. The concrete value is
// engine-specific (it wraps a *sql.Tx under both the DBOS and FSM drivers).
type Tx interface {
	// Binding returns the engine-specific transaction handle the ledger enlists
	// its write in (e.g. *sql.Tx). Returns nil for in-memory/test transactions.
	Binding() any
}

// Ledger is the double-entry money store. Implementations MUST honour
// IdempotencyKey for exactly-once.
//
// Each method takes the step's Tx: because the ledger schema is co-located in
// the lane's Postgres, the posting commits in the SAME transaction as the
// durable step-completion write. THIS is what makes settlement literally
// exactly-once (R-OUT-5) — there is no window where the step is recorded but the
// money has not moved, or vice versa. (A nil Tx is permitted for callers that
// run outside a durable step, falling back to idempotency-key + reconciliation.)
type Ledger interface {
	// Reserve holds funds (debtor side) without finalising — outward step 4.
	Reserve(ctx context.Context, tx Tx, op LedgerOp) (Receipt, error)
	// Finalize converts a prior Reserve into a settled debit — outward ACCP.
	Finalize(ctx context.Context, tx Tx, op LedgerOp) (Receipt, error)
	// Release reverses a prior Reserve — outward RJCT / compensation.
	Release(ctx context.Context, tx Tx, op LedgerOp) (Receipt, error)
	// Credit posts funds to a beneficiary (or a suspense/hold account) — inward.
	Credit(ctx context.Context, tx Tx, op LedgerOp) (Receipt, error)
}

// ---------------------------------------------------------------------------
// Idempotency store — keyed dedup with prior-outcome replay.
// ---------------------------------------------------------------------------

// IdempotencyStore records the outcome of an operation under a key so retries
// (client re-POST, HKICL retransmit) replay the original result instead of
// re-executing. PayloadHash guards against the "same key, different payload"
// attack/bug (HKICL retransmit byte-equality recheck, see lane §5/§6).
type IdempotencyStore interface {
	// Claim atomically records (key, payloadHash). Returns won=true if this caller
	// is first. If won=false, prior is the stored outcome and priorHash the stored
	// payload hash (caller MUST verify payloadHash == priorHash before replay).
	Claim(ctx context.Context, key string, payloadHash []byte, ttl time.Duration) (won bool, prior []byte, priorHash []byte, err error)
	// Complete attaches the final outcome bytes to a previously-claimed key.
	Complete(ctx context.Context, key string, outcome []byte) error
	// Release removes a claim so a failed-before-commit op can be safely retried.
	Release(ctx context.Context, key string) error
}

// ---------------------------------------------------------------------------
// ISO 20022 toolkit — build/parse, version-pinned per scheme profile.
// ---------------------------------------------------------------------------

// MsgKind enumerates the FPS message types the lane uses.
type MsgKind string

const (
	Pacs008 MsgKind = "pacs.008" // FI-to-FI customer credit transfer
	Pacs002 MsgKind = "pacs.002" // payment status report
	Pacs004 MsgKind = "pacs.004" // payment return
	Pacs028 MsgKind = "pacs.028" // payment status request
	Camt054 MsgKind = "camt.054" // debit/credit notification
)

// ISOMessage is a parsed, validated ISO 20022 message. Raw is the canonical
// on-wire bytes (persisted for audit + retransmit byte-equality).
type ISOMessage struct {
	Kind    MsgKind
	UETR    string
	MsgID   string
	TxID    string
	Raw     []byte
	Fields  map[string]string // scheme-profile-extracted fields
}

// ISO20022 builds and parses messages against a pinned scheme profile. The
// profile (versions, clearing-system id, reason-code map) is supplied by the
// lane, keeping the kernel scheme-agnostic.
type ISO20022 interface {
	Build(ctx context.Context, kind MsgKind, fields map[string]string) (ISOMessage, error)
	Parse(ctx context.Context, raw []byte) (ISOMessage, error)
	// Profile reports the pinned schema versions, for audit + the CONTRACT-ASSUMPTION markers.
	Profile() map[MsgKind]string
}

// ---------------------------------------------------------------------------
// Observability — money state is sourced from the DB, never an index.
// ---------------------------------------------------------------------------

// Observer emits metrics/traces. The MONEY state of record is always Postgres;
// Observer is for SLOs and dashboards only, never a source of truth for balances.
type Observer interface {
	Counter(name string, tags map[string]string, delta int64)
	Latency(name string, tags map[string]string, d time.Duration)
	StartSpan(ctx context.Context, name string) (context.Context, func(err error))
}

// ---------------------------------------------------------------------------
// Reconciliation — on the correctness path, not a daily nicety.
// ---------------------------------------------------------------------------

// ReconExceptionKind classifies a tie-out break.
type ReconExceptionKind string

const (
	ExAcceptedNoStatement ReconExceptionKind = "accepted_no_statement"   // we ACCP'd, no camt
	ExStatementNoRecord   ReconExceptionKind = "statement_no_record"     // camt shows movement we don't have
	ExAmountMismatch      ReconExceptionKind = "amount_mismatch"
	ExAcceptedNotSettled  ReconExceptionKind = "accepted_not_settled"    // ACCP but ledger never moved
)

// ReconExceptionSink receives tie-out breaks for the ops/repair queue.
type ReconExceptionSink interface {
	Raise(ctx context.Context, key string, kind ReconExceptionKind, detail map[string]string) error
}

// Reconciler ingests camt statements and performs the UETR-keyed 3-way tie-out
// (camt ↔ lane txn ↔ ledger). Runs intraday for a real-time rail.
type Reconciler interface {
	IngestStatement(ctx context.Context, raw []byte) error
	TieOut(ctx context.Context, since time.Time) error
}

// ---------------------------------------------------------------------------
// Kernel bundle — what a lane is handed at construction.
// ---------------------------------------------------------------------------

// Kernel is the set of contracts a lane consumes. A lane receives one of these
// and owns everything else (its workflows, state machine, scheme profile, schema).
type Kernel struct {
	Ledger      Ledger
	Idem        IdempotencyStore
	ISO         ISO20022
	Observer    Observer
	Recon       Reconciler
	ReconErrors ReconExceptionSink
}
