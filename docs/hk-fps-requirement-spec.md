# HK-FPS Lane — Finalized Requirement Spec (v1)

> This is the **binding, testable requirement spec** for the HK-FPS lane and the
> **input format** for the migration factory. Each component (`CMP-*`) is a unit
> the factory generates and verifies independently. Each requirement (`R-*`) is
> testable; acceptance criteria map to gate checks. Items depending on unconfirmed
> external facts carry a `[ASSUMPTION: <id>]` tag referencing the HKICL questionnaire.

- **Architecture of record:** `docs/hk-fps-lane-architecture.md`
- **External facts:** `docs/hkicl-contract-questionnaire.md`
- **Contracts consumed:** `kernel/` (Ledger, Idempotency, ISO20022, Observer, Reconciler), `lane/durable` (Runtime, WorkflowCtx)
- **Language:** Go · **Engine:** DBOS via `lane/durable` (FSM fallback, same tables)

---

## 1. Scope (v1)

In: HK-FPS credit transfers, **outward** (we initiate) and **inward** (we receive), HKD and CNY [ASSUMPTION: D1], same-currency clearing, proxy + account addressing, reconciliation, returns. Out: scheduled/recurring, request-to-pay, batch, cross-currency FX.

---

## 2. Non-functional requirements (NFR)

| ID | Requirement | Acceptance criterion | Source |
|----|-------------|----------------------|--------|
| R-NFR-1 | Outward client acceptance p99 < 50ms | Load test: POST → 202 p99 < 50ms; the only sync work is one durable insert | arch §4 |
| R-NFR-2 | Inward decision within HKICL window | Decision (resolve+postability+screen+respond) p99 inside window [ASSUMPTION: C1]; hard deadline enforced | arch §5 |
| R-NFR-3 | Exactly-once at the ledger boundary | No money posting executes twice for one logical op, proven by idempotency-key + `(workflow_id,leg)` unique constraint tests | arch §6 |
| R-NFR-4 | Lane isolation | Lane connects only to its own Postgres; no shared runtime/config; verified by config/dependency audit | arch §2 |
| R-NFR-5 | RPO≈0 on the money path | Decision record + ledger postings on sync standby; DR failover test resumes in-flight workflows | arch §7 |
| R-NFR-6 | Audit immutability | Raw ISO payloads append-only + WORM-anchored; DBA cannot silently alter | arch §7 |
| R-NFR-7 | Engine swappability | DBOS and FSM drivers both satisfy `durable.Runtime`; conformance suite passes on both | arch §1 |

---

## 3. Components (factory units)

Each `CMP-*` is generated + gated independently. `contracts` lists the interfaces it may use; `mustNotImport` enforces isolation; `accepts` lists the R-* it satisfies.

### CMP-1 — Outward intake handler
- **Does:** validate request, claim idempotency (key = `Idempotency-Key` header), `durable.Start("OutwardCreditTransfer", pmtId)`, return 202 `{paymentId, RECEIVED}`. One durable insert only.
- **contracts:** `kernel.IdempotencyStore`, `durable.Runtime`
- **mustNotImport:** any engine package, `kernel.Ledger` (no money on the sync path)
- **accepts:** R-NFR-1, R-OUT-1, R-IDEM-1

### CMP-2 — Outward credit-transfer workflow
- **Does:** the durable state machine `RECEIVED → VALIDATED → [PROXY_RESOLVED] → CLEARED_FOR_RISK → FUNDS_RESERVED → SUBMITTED → {SETTLED|REJECTED|INDETERMINATE→…}`. Steps: validate, resolveProxy, riskGate, reserveFunds, buildPacs008, submitPacs008, then `Recv("clearing", T)`.
- **contracts:** `durable.WorkflowCtx`, `kernel.Ledger`, `kernel.ISO20022`, `kernel.Observer`
- **accepts:** R-OUT-2..R-OUT-7, R-IDEM-2, R-IDEM-3

### CMP-3 — Outward clearing-response + timeout resolver
- **Does:** on `pacs.002 ACCP` → `Finalize`; on `RJCT` → `Release`; on **timeout → INDETERMINATE, quarantine funds, query pacs.028/camt, never auto-refund.**
- **contracts:** `kernel.Ledger`, `kernel.ISO20022`, `durable.WorkflowCtx`
- **accepts:** R-OUT-8, R-OUT-9, R-TMO-1, R-TMO-2

### CMP-4 — Inward ingress + dedupe
- **Does:** parse pacs.008, `INSERT inward_txn ON CONFLICT(uetr) DO NOTHING`; new → `Start("InwardDecision", uetr)`; retransmit → **recheck payload-hash equality**, replay stored pacs.002 verbatim or RJCT+alarm on mismatch.
- **contracts:** `kernel.ISO20022`, `kernel.IdempotencyStore`, `durable.Runtime`
- **accepts:** R-IN-1, R-IN-2, R-IDEM-4

### CMP-5 — Inward decision workflow (latency-budgeted)
- **Does:** resolve beneficiary **+ postability check**, AML/sanction screen (hard deadline), decide ACCP/RJCT, **persist decision + pacs.002 bytes + enqueue InwardSettlement in ONE txn**, emit pacs.002.
- **contracts:** `durable.WorkflowCtx` (incl. `Tx.EnqueueWorkflow`), `kernel.ISO20022`, `kernel.Observer`
- **accepts:** R-IN-3..R-IN-7, R-NFR-2

### CMP-6 — Inward settlement workflow
- **Does:** `Credit(key=uetr)` beneficiary/hold account; on terminal failure → `ReturnWF` (pacs.004). Asynchronous, durable, exactly-once.
- **contracts:** `kernel.Ledger`, `kernel.ISO20022`, `durable.WorkflowCtx`
- **accepts:** R-IN-8, R-IN-9, R-IDEM-5

### CMP-7 — Reconciliation + sweeper
- **Does:** ingest camt, 3-way UETR tie-out, raise exceptions; sweeper re-drives rows stuck past SLA (OCC/no-op-if-resolved).
- **contracts:** `kernel.Reconciler`, `kernel.ReconExceptionSink`, `kernel.Ledger`
- **accepts:** R-REC-1, R-REC-2, R-TMO-2

---

## 4. Functional requirements (testable)

### Outward
- **R-OUT-1** Intake returns 202 with a server-generated `paymentId`; never blocks on downstream.
- **R-OUT-2** Reject currency ∉ {HKD,CNY} at validate with no funds moved.
- **R-OUT-3** Proxy resolution is fresh-at-submit; no durable cache without TTL/revalidation. [ASSUMPTION: E2]
- **R-OUT-4** Risk decline is terminal & clean (pre-money); not retried as an error.
- **R-OUT-5** `reserveFunds` and the step-completion record commit in one transaction.
- **R-OUT-6** `pacs.008` uses deterministic `EndToEndId/TxId` from `pmtId`; resend is byte-identical; **never mint a new id on retry.** [ASSUMPTION: B1]
- **R-OUT-7** Outward retry horizon ≤ HKICL dedupe window. [ASSUMPTION: B1]
- **R-OUT-8** `pacs.002 ACCP` → `Finalize` (key `finalize:<pmtId>`), retried until success + alarm → SETTLED.
- **R-OUT-9** `pacs.002 RJCT` → `Release` (key `release:<pmtId>`) → REJECTED.

### Timeout / indeterminate
- **R-TMO-1** Clearing timeout ⇒ state INDETERMINATE; funds quarantined in PENDING_INVESTIGATION; **no auto-refund.** [ASSUMPTION: B2]
- **R-TMO-2** Resolution via pacs.028/camt: SETTLED→finalize; NOT_FOUND/REJECTED→release; STILL_PENDING→bounded re-query to absolute deadline then ops-escalate.

### Inward
- **R-IN-1** Inward dedupe on `uetr` PRIMARY KEY (`ON CONFLICT DO NOTHING`).
- **R-IN-2** Retransmit replays stored `pacs.002` verbatim **only after payload-hash equality recheck**; mismatch → RJCT + alarm. [ASSUMPTION: C3]
- **R-IN-3** Postability proven before ACCP (account exists/open/unblocked, currency match, ledger reachable); not-postable → RJCT (AC04/AC06/AC03). [ASSUMPTION: C5]
- **R-IN-4** Hard sanctions hit ⇒ always RJCT; never park.
- **R-IN-5** Screening timeout/needs-review ⇒ policy default ACCP-into-HOLD (suspense sub-ledger), gated by HKMA legality. [ASSUMPTION: C4]
- **R-IN-6** Decision + serialized pacs.002 bytes persisted **before** any wire send.
- **R-IN-7** ACCP decision commit and `InwardSettlement` enqueue are **one atomic transaction** (no accept-without-credit).
- **R-IN-8** Inward credit uses `key=uetr` (exactly-once even on retransmit-driven re-entry).
- **R-IN-9** Post-ACCP settlement failure ⇒ `pacs.004` return; never silently drop. [ASSUMPTION: C6]

### Idempotency (cross-cutting)
- **R-IDEM-1..5** as referenced above; plus belt-and-suspenders unique constraint on `(workflow_id, leg)` guarding double-post independent of engine internals.

### Reconciliation
- **R-REC-1** Intraday 3-way tie-out (camt ↔ lane txn ↔ ledger) keyed by UETR. [ASSUMPTION: F1,F3]
- **R-REC-2** Every txn reaches a terminal state; sweeper escalates stuck rows; sweeper + durable timer use no-op-if-resolved semantics.

---

## 5. Gate definition (what "done" means for any CMP)

A generated component passes only when ALL hold:

1. **Compiles:** `go build ./...`
2. **Vets:** `go vet ./...`
3. **Isolation:** does not import any package in its `mustNotImport` list (static check).
4. **Contracts only:** all kernel/engine access goes through the declared `contracts` interfaces (no concrete-type imports).
5. **Tests pass under race:** `go test -race ./...`, including the mandated adversarial tests:
   - duplicate/concurrent → exactly one money posting,
   - retransmit with mismatched payload → RJCT+alarm,
   - clearing timeout → INDETERMINATE (not refund),
   - crash-after-decision → pacs.002 replay + settlement still scheduled.
6. **Assumption markers:** every money path touching an unconfirmed external fact carries `// CONTRACT-ASSUMPTION(<id>): ...`.

The migration factory enforces 1–6 automatically; a human reviews any diff that moves money before merge.
