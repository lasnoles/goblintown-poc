# HK-FPS Outward & Inward Lane — Final Recommended Architecture

> Status: **RECOMMENDED FOR BUILD** · Scope: **Hong Kong FPS (HKD/CNY), one isolated process** · Engine: **DBOS durable execution on the lane's own Postgres** · Author: Lead Architect · Date: 2026-06-07

This is the binding architecture for the HK-FPS lane and the reference template for the remaining 29 country×product lanes. It synthesizes the panel, adopts DBOS-on-lane-Postgres, and **fixes the four correctness holes** the panel flagged: outward timeout auto-compensation, inward accept-before-postability, the non-atomic accept→credit handoff, and SDK-maturity exposure.

---

## 1. Recommendation & rationale

**Decision: Durable execution via DBOS, with all durable state in the lane's own Postgres. The lane's data model — not the DBOS library — is the durable asset.**

### Why DBOS wins for *this* lane

The primary mandate is to **escape self-managed-distributed-system operational burden** (they were burned by self-managed Kafka). Evaluated against that mandate:

| Option | Operational surface | Isolation/blast-radius | Verdict |
|---|---|---|---|
| **Self-hosted Temporal** | frontend+history+matching+worker services, SQL persistence, **OpenSearch** for visibility (an ES cluster with shard/disk/upgrade pain). ×30 lanes = the Kafka-class burden, re-spawned. | One cluster shared = cross-country blast radius returns; 30 clusters = ops explosion. | **Reject.** Recreates the exact burden being escaped. |
| **Temporal Cloud** | Low ops. | Breaks "no shared control plane / blast-radius-per-lane." Clearing data transits a multi-tenant control plane → HKMA residency friction. | **Reject.** Violates isolation + residency. |
| **DBOS on lane Postgres** | Durable execution = **a library + the Postgres the lane already needs** for the ledger. No broker, no orchestrator cluster, no ES. | Workers connect only to lane Postgres → a workflow *physically cannot* be scheduled/recovered by another country. Isolation is structural, not configured. | **ADOPT.** |
| **Hand-rolled FSM on Postgres** | Same datastore, but you build/operate durable timers, sweepers, exactly-once wakeup yourself. | Identical isolation. | **Adopt as the pre-committed fallback** (same tables, see §1 fallback). |

Three properties make DBOS uniquely correct for a *settlement* system:

1. **The dual-write is killed at the money boundary.** The DBOS step-completion record and the ledger posting commit in **one local Postgres transaction**. There is no outbox-poller / 2PC window between "the step ran" and "the money moved." This is strictly better than the legacy outbox+Debezium pattern for the ledger legs — and it is the technical heart of exactly-once settlement.
2. **Isolation is structural.** State, queues, timers, idempotency, and audit all live in schema `fps_hk` on one Postgres instance. There is no shared runtime an HK change can leak through. The "reuse-by-config cross-country incident" class is impossible by construction.
3. **DR is simpler than any broker design.** Timers/queues/await-state live in the same Postgres that is physically replicated. Failover resumes in-flight workflows from `workflow_status` — no separate broker replay to reconcile.

### The honest counter-risk and how we neutralize it

The DBOS **Go SDK is new** (published weeks before go-live). We refuse to bet exactly-once HKD/CNY settlement on an unproven library's internal recovery/timer/signal correctness. Mitigation is **structural, not "we'll test harder"**:

- **Thin internal interface** (`lane/durable`) wraps every DBOS primitive we use (`StartWorkflow`, `RunStep`, `RunTransaction`, `Send`/`Recv`, durable timer). The lane code never imports DBOS directly.
- **The durable asset is the data model.** All workflow/step/idempotency state lives in lane-owned tables we control (see §8). DBOS is *a writer* to those tables, not the schema owner.
- **Pre-committed fallback:** a hand-rolled FSM driver (`SKIP LOCKED` + OCC `state_version` CAS, the panel's #2 design) implements the *same* interface over the *same* tables. Swapping engines is a driver change, not a rewrite. We **build the fallback driver in parallel for the two highest-risk primitives** (durable async-await on pacs.002, durable timer) so we are never blocked on SDK-internal bugs we cannot see.
- **No reliance on SDK workflow-versioning for in-flight money.** See §7 blue/green + drain SLO.

---

## 2. Deployment topology & how isolation is enforced

**One process. One Postgres instance (not merely a schema). One KMS key. One IaC/CI pipeline. Zero shared runtime config.**

```
                         ┌───────────────────────── HK-FPS LANE (isolated) ─────────────────────────┐
   HKICL / HKICL        │                                                                            │
   FPS Clearing  ──────▶│  [Ingress: TLS, mTLS to HKICL]                                             │
        ▲               │     ├─ /v1/fps/credit-transfers   (outward intake, client-facing)          │
        │               │     ├─ /internal/hkicl/pacs008    (inward from clearing)                   │
        │               │     └─ /internal/hkicl/pacs002    (outward clearing response)              │
        │               │                                                                            │
        └───── pacs ────│  [DBOS workers]  ──── all connect ONLY to ───▶  [Lane Postgres: fps_hk]    │
                        │     OutwardCreditTransfer WF                       - workflow_status        │
                        │     InwardDecision WF (fast)                       - operation_outputs      │
                        │     InwardSettlement WF (durable)                  - ledger (co-located)    │
                        │     ReturnWF (pacs.004)                            - idempotency            │
                        │     ReconWF / Sweepers                             - audit (append-only)    │
                        │                                                                            │
                        │  [Kernel client libs]  ── ledger / idem / ISO20022 / observ / recon ──     │
                        │                                                    │ sync standby (RPO~0)   │
                        └────────────────────────────────────────────────────┼───────────────────────┘
                                                                  async replica (2nd HKMA region, DR)
   ── Tamper-evident audit anchor: append-only payload log → external WORM/object-lock store ──
```

**Isolation enforcement (provable, not aspirational):**

- **Own Postgres instance**, own DB role with `GRANT`s scoped to `fps_hk` only, own KMS CMK. A runaway HK worker, a bad migration, or HK Postgres saturation **cannot reach another lane** — there is no shared instance, topic, cluster, or config object.
- **Config is baked into the deploy artifact**, not read from a global config service. A bad config push can only break HK-FPS.
- **No shared control plane.** DBOS schedules from lane Postgres; there is nothing for another country to recover our workflows from, or for us to recover theirs.
- **Residency:** all clearing-adjacent data (raw ISO payloads, message ids, settlement state) lives only in HKMA-acceptable regions. No OpenSearch, no multi-tenant cloud control plane holds regulated data.

---

## 3. Rails kernel contracts consumed vs lane-owned code

The lane **consumes kernel contracts; it does not fork the kernel.** Kernel primitives are accessed through client libraries; the lane owns all HK-FPS-specific logic.

| Kernel contract (consumed) | Interface shape | Lane responsibility on top |
|---|---|---|
| **Ledger** | `Reserve/Finalize/Release/Credit/Transfer(op{IdempotencyKey, ...}) → Receipt` | **Co-locate the ledger schema in `fps_hk`** so step+ledger commit in one txn (true exactly-once). HK account model, HKD/CNY, suspense/hold accounts. |
| **Idempotency store** | `PutIfAbsent(key) / Get(key) → priorOutcome` | Choose keys (UETR, `reserve:/finalize:/release:` etc.); **revalidate payload equality** on conflict (see §6). |
| **ISO 20022 toolkit** | `Build/Parse(pacs008/002/004/028, camt)` | HK-FPS profile: HKICL clearing-system id, HKD/CNY, proxy fields, reason-code mapping. |
| **Durable-execution runtime** | (DBOS, via `lane/durable` wrapper) | Workflow definitions, step boundaries, retry policy, timers. Wrapper enables the FSM fallback. |
| **Observability** | metrics/traces/log sinks | Lane SLOs (inward window p99, outward await), money-state dashboards. **Money state source of truth = Postgres only, never an eventually-consistent index.** |
| **Reconciliation** | camt ingest + 3-way tie-out engine | HK matching rules, exception queue, repair workflows. Recon is **on the correctness path** here (see §7), not a daily nicety. |

**Lane-owned (never shared):** the state machines, HK reason-code maps, screening-timeout policy, proxy-resolution freshness rules, the `fps_hk` schema, the deploy artifact + config, the `lane/durable` wrapper, the FSM fallback driver.

---

## 4. OUTWARD workflow

**Two clocks, hard-separated.** Client acceptance is synchronous and fast (<50ms p99 = one durable insert). Settlement is fully asynchronous in the durable workflow.

```
POST /v1/fps/credit-transfers  (Idempotency-Key header == workflow ID)
  1. authn/z + schema validate (in-memory)
  2. idempotency check (kernel store, PK lookup)
  3. DBOS.StartWorkflow(OutwardCreditTransfer)   // ONE insert: workflow_status + idem record, same txn
  4. return 202 { paymentId, status: RECEIVED }
```

**State machine:** `RECEIVED → VALIDATED → [PROXY_RESOLVED] → CLEARED_FOR_RISK → FUNDS_RESERVED → SUBMITTED → {SETTLED | REJECTED | INDETERMINATE → SETTLED|TIMED_OUT | RETURNED | FAILED_FATAL}`

**Steps, timers, compensation, ISO messages:**

| # | Step | ISO msg | Retry | Compensation/notes |
|---|---|---|---|---|
| 1 | `validate` (ccy∈{HKD,CNY}, fields) | — | none (business-fatal) | no funds moved → clean fail |
| 2 | `resolveProxy` (if proxy) | — | 4×, expo; **resolution is fresh-at-submit, no stale cache** | definitive not-found → decline |
| 3 | `riskGate` (fraud+limit+sanction) | — | 3× transient; a DECLINE *decision* is terminal not error | pre-money decline → clean reject |
| 4 | `reserveFunds` (LEDGER) key `reserve:pmtId` | — | 5×, expo | **step+ledger in one txn** |
| 5 | `buildPacs008` then `submitPacs008` | **pacs.008** out | build: none; submit: 6× on Timeout/5xx/ConnReset, **identical bytes every retry** | stable `EndToEndId/TxId` ⇒ HKICL dedupes resends; **never mint a new id on retry** |
| 6 | `RecvWithTimeout("clearing", T)` | **pacs.002** in | durable wait | out-of-band pacs.002 → ingress `DBOS.Send(pmtId,"clearing",...)` |

**Clearing response handling:**

- **pacs.002 ACCP/ACSC** → `finalizeLedger` (key `finalize:pmtId`, retried until success + alarm) → `SETTLED` → notify + recon.emit.
- **pacs.002 RJCT** → `compensate`: `releaseFunds` (key `release:pmtId`, retried until success + alarm) → `REJECTED` → notify.
- **Timeout (no pacs.002)** → **`INDETERMINATE`, NOT auto-refund** (fixes the panel's biggest outward hole).

**The timeout fix (critical correctness):** a timeout does **not** mean rejection — HKICL may have settled and the pacs.002 was merely delayed/lost. Auto-refunding on timeout is the classic FPS double-credit/loss bug. So:

```
handleTimeout:
  state → INDETERMINATE; move held funds to PENDING_INVESTIGATION sub-ledger (still quarantined, NOT refunded)
  resolveSettlementStatus: pacs.028 status request (OrgnlTxId/EndToEndId)  // or camt recon if FPS lacks pacs.028
     SETTLED   → finalizeLedger (key finalize:pmtId) → SETTLED
     NOT_FOUND/REJECTED → compensate (release) → TIMED_OUT
     STILL_PENDING → DBOS.Sleep, bounded re-query against an absolute deadline; escalate to recon/ops
```

The customer-facing status during this window is `PROCESSING`, never "failed." Reversal happens **only** after HKICL confirms non-settlement.

**Sequence sketch (outward):**
```
Client → Ingress: POST credit-transfer (Idem-Key)
Ingress → Postgres: insert workflow_status + idem (1 txn)
Ingress → Client: 202 RECEIVED
Worker: validate → [resolveProxy] → riskGate
Worker → Ledger: Reserve(reserve:pmtId)            [step+ledger 1 txn]
Worker → HKICL: pacs.008 (stable EndToEndId/TxId)
Worker: park on RecvWithTimeout("clearing", T)
HKICL → Ingress: pacs.002
Ingress → Worker: DBOS.Send(pmtId,"clearing")
  ACCP → Ledger.Finalize(finalize:pmtId) → SETTLED → notify
  RJCT → Ledger.Release(release:pmtId)  → REJECTED → notify
  timeout → INDETERMINATE → pacs.028/camt → SETTLED | TIMED_OUT(+release)
[later] HKICL → pacs.004 → ReturnWF (reversal, keyed to original EndToEndId)
```

---

## 5. INWARD workflow + tight pacs.002 window strategy

**Core principle: decision is synchronous/fast; settlement (credit) is asynchronous/durable. Two workflows joined by one state row.** This keeps the ledger off the pacs.002 critical path.

### Ingress + dedupe (HKICL retransmit safety)

Front door, one Postgres txn: parse/validate → `INSERT inward_txn ... ON CONFLICT (uetr) DO NOTHING`.
- **Insert won** → start `InwardDecision` with `workflowID = uetr` (DB unique constraint **and** DBOS workflow-id idempotency = belt-and-suspenders).
- **Conflict (retransmit)** → if a response was already sent, **replay the stored pacs.002 bytes verbatim**; **revalidate that the retransmitted payload is byte-identical** to the stored one before replaying (fixes the panel's reused-MsgId-different-payload gap) — mismatch → RJCT + alarm. If still in-flight, do not re-process; await the single keyed workflow's result.

### Decision workflow (synchronous, latency-budgeted)

Budget (target well inside the HKICL window): validate ~10ms · beneficiary resolve ~50–150ms · screening ~100–600ms · decide+persist+serialize pacs.002 ~20ms.

1. **Beneficiary resolution + POSTABILITY check** — resolve proxy (fresh, no stale binding) **and prove the credit can land**: account exists, open, not blocked/dormant, currency matches, ledger reachable. **This fixes the panel's #1 inward hole: we never ACCP a credit that is merely sanction-clean but not postable.** Not postable → RJCT (`AC04/AC06/AC03`).
2. **AML/sanction screening** — hard deadline (e.g. 600ms). Outcomes:
   - CLEAR → ACCP.
   - HARD sanctions hit → **always RJCT** (`AM05`/regulatory) — never park.
   - Timeout/NEEDS-REVIEW → policy default **ACCP-into-HOLD**: accept to clearing but credit a **suspense/hold sub-ledger**, not available balance, pending review. (Per-lane HK-only switch; RJCT-and-resubmit is the simpler alternative.)
3. **Decision + persist (one Postgres txn): write `state`, `decision`, and the serialized pacs.002 bytes** — *before* any handoff. A crash after this commit still has a definitive answer to replay.
4. **Atomic accept→credit handoff (fixes the panel's dual-write hole):** in the **same transaction** that commits the ACCP decision + pacs.002 bytes, enqueue the `InwardSettlement` workflow (DBOS queue insert is a row in the *same* lane Postgres — true transactional enqueue, no cross-datastore dual-write). Then emit pacs.002. If the process crashes after the commit but before the wire send, the persisted pacs.002 is replayed on retransmit and settlement is already durably scheduled — **no silent money loss, no accept-without-credit.**

### Settlement workflow (asynchronous, durable, exactly-once)

1. `Credit` beneficiary (or hold account), **idempotency key = `uetr`** → exactly-once; `SETTLING → SETTLED`.
2. Hold-release workflow on screening clearance (ledger transfer keyed by `uetr`).
3. **Terminal settlement failure → pacs.004 RETURN** (we already said ACCP; we cannot un-accept). `RETURNING → RETURNED`. Because postability was proven in Decision step 1, this path is now rare (race only), not routine.

**Sequence sketch (inward):**
```
HKICL → Ingress: pacs.008
Ingress → Postgres: INSERT inward_txn ON CONFLICT(uetr) DO NOTHING
  conflict → replay stored pacs.002 (after payload-equality recheck); STOP
  new → start InwardDecision(workflowID=uetr)
Decision: resolve beneficiary + POSTABILITY  → screening(deadline)
  RJCT (not postable | sanctions hit | timeout-policy=reject)
  ACCP (clear | timeout-policy=hold)
Decision → Postgres: [decision + pacs.002 bytes + ENQUEUE InwardSettlement]  (1 txn)
Decision → HKICL: pacs.002 (ACCP/RJCT)
Settlement → Ledger: Credit(key=uetr)  → SETTLED → notify
  settlement fails → ReturnWF → pacs.004 → RETURNED
[recon] camt ↔ inward_txn ↔ ledger 3-way tie-out
```

---

## 6. Idempotency & exactly-once settlement

- **Outward client retry:** `Idempotency-Key` HTTP header == DBOS workflow ID ⇒ a re-POST attaches to the same workflow; **no double payment, structurally.**
- **Ledger keys (distinct, never collide):** `reserve:pmtId`, `finalize:pmtId`, `release:pmtId` (outward); `uetr` for inward credit, `uetr+return` for reversals.
- **pacs.008 to HKICL:** deterministic `MsgId/EndToEndId/TxId` from `pmtId`; resend identical bytes on ambiguous send → HKICL dedupes ⇒ exactly one pacs.002. **Never mint a new id on retry** (classic double-spend).
- **Inward retransmit:** `uetr` PRIMARY KEY + `INSERT ON CONFLICT DO NOTHING`; replay stored pacs.002 verbatim — **but only after revalidating the retransmitted payload is byte-identical**; mismatch → RJCT + alarm (closes the reused-MsgId-mismatch gap).
- **Exactly-once at the ledger boundary:** because the ledger schema is **co-located in `fps_hk`**, the DBOS step-output write and the ledger posting commit in **one local transaction** — literal exactly-once, no dual-write window. (If the kernel ledger were ever remote, it degrades to idempotency-key + nightly camt reconciliation; we mandate co-location precisely to avoid that.)
- **Business-key guard:** unique constraint on `(workflow_id, leg)` as a belt-and-suspenders double-post guard independent of engine internals.

---

## 7. Failure, timeout & reconciliation

- **Money-moving steps retry until success + alarm** (`finalize`, `release`, `credit`); pre-money steps fail clean and compensate.
- **Outward timeout = `INDETERMINATE`, never auto-refund** (§4). Funds quarantined in a sub-ledger; resolved by pacs.028/camt before any reversal.
- **Accept-after-timeout race (outward) & RJCT-after-credit (inward) need an explicit fence, not "drop the loser":**
  - *Outward:* the timeout path transitions to `INDETERMINATE` (not directly to compensation), so a late pacs.002 ACCP and the timer cannot both move money — `finalize` and `release` are guarded by the workflow's single durable state + the `(workflow_id, leg)` unique key; whichever leg commits first wins and the other is a no-op.
  - *Inward:* RJCT is committed in the **same transaction** that records the terminal decision; settlement is only ever enqueued on ACCP. There is no path where RJCT-on-wire coexists with a scheduled credit, because the enqueue and the decision are one atomic act.
- **Reconciliation is on the correctness path, not a daily nicety.** Because both the outward `INDETERMINATE` window and inward returns ultimately backstop against camt, recon runs **intraday** (not just EOD): camt.052/.053/.054 ↔ `inward_txn`/outward workflow ↔ ledger, three-way tie-out keyed by UETR/EndToEndId. Exceptions (ACCP-no-statement, statement-no-record, amount mismatch, ACCP-but-settlement-failed) → ops queue + repair workflow. Intraday cadence bounds the "money is wrong" window for a real-time rail.
- **Completeness invariant + sweeper:** every txn must reach a terminal state; a sweeper re-drives or escalates rows stuck past SLA. The sweeper and the durable timer both use OCC/`(workflow_id,leg)` no-op-if-resolved semantics so the two timeout paths cannot double-act.
- **DR:** sync standby in-region for RPO~0 on the money path; async replica in a 2nd HKMA-acceptable region for regional DR. **Reconcile the RPO/SLA tension explicitly:** the inward critical write is the *decision + pacs.002 bytes* row; we size it (and keep the large raw-XML blob write off the synchronous-ack path where it threatens the window) so the sync-replica ack fits the inward budget. If measured p99 cannot hold both, the documented call is RPO~0 on the decision record with raw-payload persistence allowed to lag to the async replica — never the reverse.
- **Audit immutability:** append-only audit tables **plus** the raw ISO payload anchored to an **external WORM/object-lock store** with segregation of duties, so a DBA with `fps_hk` schema access cannot silently alter the regulatory record.
- **Deploy safety for 24/7 in-flight money:** **blue/green with a drain SLO** — new version takes new workflows; old version drains in-flight awaits to terminal (or to a safe `INDETERMINATE`) before retirement. We do **not** rely on SDK in-flight workflow version-pinning. The `lane/durable` wrapper + FSM fallback means a bad SDK deploy cannot brick replay of in-flight money-moving workflows.

---

## 8. Data model (lane-owned schema `fps_hk`)

```sql
-- OUTWARD
CREATE TABLE outward_payment (
  pmt_id          text PRIMARY KEY,           -- == client Idempotency-Key == workflow id
  end_to_end_id   text NOT NULL UNIQUE,        -- deterministic from pmt_id
  tx_id           text NOT NULL UNIQUE,
  state           text NOT NULL,              -- RECEIVED..SETTLED/REJECTED/INDETERMINATE/TIMED_OUT/RETURNED/FAILED_FATAL
  debtor_acct     text NOT NULL,
  beneficiary     jsonb NOT NULL,             -- resolved at submit (fresh)
  amount          numeric(20,4) NOT NULL,
  currency        text NOT NULL CHECK (currency IN ('HKD','CNY')),
  clearing_ref    text,
  reject_reason   text,
  state_version   bigint NOT NULL DEFAULT 0,  -- OCC for FSM-fallback parity
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE outward_step (                    -- append-only transition/audit log
  pmt_id text NOT NULL, leg text NOT NULL, outcome jsonb NOT NULL, at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (pmt_id, leg)                     -- (workflow_id,leg) double-post guard
);

-- INWARD
CREATE TABLE inward_txn (
  uetr            uuid PRIMARY KEY,            -- natural idempotency key
  msg_id          text NOT NULL,
  end_to_end_id   text NOT NULL,
  raw_pacs008     bytea NOT NULL,             -- canonical; also anchored to external WORM
  payload_hash    bytea NOT NULL,            -- for retransmit payload-equality recheck
  state           text NOT NULL,             -- RECEIVED|DECIDING|ACCEPTED|REJECTED|SETTLING|SETTLED|HOLD|RETURNING|RETURNED|FAILED
  decision        text,                      -- ACCP|RJCT (+reason)
  pacs002_payload bytea,                      -- replayed verbatim on retransmit
  pacs002_sent_at timestamptz,
  amount          numeric(20,4) NOT NULL,
  currency        text NOT NULL CHECK (currency IN ('HKD','CNY')),
  state_version   bigint NOT NULL DEFAULT 0,
  created_at      timestamptz NOT NULL DEFAULT now(),
  updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE inward_step (                     -- append-only audit log
  uetr uuid NOT NULL, leg text NOT NULL, outcome jsonb NOT NULL, at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (uetr, leg)
);

-- SHARED (lane-owned): kernel ledger schema co-located here; idempotency table;
-- DBOS-managed workflow_status/operation_outputs (written via lane/durable wrapper);
-- recon_exception(uetr/pmt_id, kind, detail, status) for the exception queue.
```

`state_version` exists on both head tables so the FSM-fallback driver (OCC CAS) is a drop-in over the identical schema.

---

## 9. Honest risks & what to de-risk first

| Risk | Severity | De-risk first? |
|---|---|---|
| **DBOS Go SDK maturity** (durable timers at scale, await/recovery races, version-pinning) — the exact features we depend on most | High | **YES — #1.** Build the `lane/durable` wrapper + FSM-fallback driver for async-await and durable-timer *now*; run crash/recovery + queue-fairness chaos against both in parallel. The fallback must be demonstrably swap-in before go-live. |
| **Single Postgres = ledger + durable-engine + idempotency + audit** under 24/7 peak; a timeout-flood compensation storm degrading ledger commit latency → inward SLA breach | High | **YES — #2.** Build a quantified headroom model + load test: WAL/fsync budget, partition high-write tables (`operation_outputs`, audit), keep large raw-XML writes off the synchronous inward-ack path, cap compensation concurrency. |
| **Inward window vs RPO~0 sync-replica ack** on the same critical write | High | **YES — #3.** Measure cross-AZ sync-ack p99 against the screening+decision budget; lock the documented trade (RPO~0 on decision record, raw payload may lag) before committing SLAs. |
| **HKICL external contracts unknown:** pacs.008 dedupe window vs our retry horizon; whether FPS supports pacs.028; exact inward response window; reason-code map; pacs.004 timing/eligibility & post-finality clawback rules | High | **YES — #4.** Pin in writing with HKICL/HKMA. The whole outward-timeout and inward-return correctness story depends on these. |
| **Audit tamper-evidence** if raw payloads live only in mutable Postgres | Medium | External WORM/object-lock anchor + SoD (in design §7). |
| **CNY (CNH) vs HKD** cutoffs/clearing semantics, FX | Medium | **Explicitly scope:** same-currency clearing only for v1; per-currency cutoff handling is a named follow-up, not silent. |
| **Proxy-binding staleness** misrouting credits | Medium | Resolution fresh-at-submit, no row-cached binding without TTL/revalidation. |

---

## 10. How this lane becomes the template for the other 29 lanes (migration-factory tie-in)

This lane is deliberately built as the **reference cut** so lanes 2–30 are configuration-and-profile work, not re-architecture:

1. **Per-country×product isolated process is the unit.** The topology in §2 (own Postgres, own role/KMS, own pipeline, config baked into artifact, no shared control plane) is the factory's invariant. Each new lane is a *fork of the deploy template*, never a tenant of a shared runtime — which is exactly what kills the "reuse-by-config cross-country incident" history.
2. **Kernel contracts are the stable seam (§3).** Every lane consumes the same ledger/idempotency/ISO/observability/recon interfaces and **does not fork the kernel**. New schemes (UK FPS, SEPA Inst, etc.) supply a **scheme profile** (message set, reason codes, window, currency rules) behind the same contracts.
3. **`lane/durable` wrapper + FSM-fallback = portable durable spine.** The two-clock outward pattern, the decision/settlement split inward, the idempotency-key discipline, the timeout=INDETERMINATE rule, the atomic accept→credit handoff, and the `state_version` schema are scheme-agnostic and reusable verbatim.
4. **The data model + invariants are the asset, not the engine.** Because durability lives in lane-owned tables, a future lane could even choose the FSM driver from day one. The migration is de-risked across 30 lanes by a single proven, swappable durable layer.
5. **Recon-on-correctness-path and audit-WORM anchoring** are baked into the template, so regulatory fit (per local regulator) is a profile/config exercise, not a re-derivation.

**Net:** HK-FPS proves the pattern — *isolated process, kernel contracts, Postgres-native durable execution, exactly-once at the ledger boundary, reconciliation as a first-class safety net* — and every subsequent lane inherits it as a template, delivering the migration's core promise: **a change in one lane can never affect another.**