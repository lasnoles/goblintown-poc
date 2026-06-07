# HKICL / HKMA Contract Questionnaire — HK-FPS Lane

> Purpose: pin the **external facts** the lane's correctness depends on. Every item here is something the design *assumed* and the implementation *cannot derive*. An unanswered ⛔ item is a build blocker; an unanswered ⚠️ item ships with a documented default that MUST be revisited before go-live.
>
> Source of truth: HKICL FPS participant onboarding pack, HKICL ISO 20022 message specifications, HKMA TM/SPM guidance. Where this doc states a value, it is a **working assumption pending HKICL confirmation**, not a fact.

Legend: ⛔ blocker · ⚠️ default-and-revisit · ✅ confirmed (fill in date + source when answered)

---

## A. Messaging & connectivity

| # | Question | Why it matters | Working assumption | Status |
|---|----------|----------------|--------------------|--------|
| A1 | Exact ISO 20022 message set + versions for FPS (pacs.008, pacs.002, pacs.004, pacs.028, camt.05x)? Which `.001.0x` variants? | The ISO20022 toolkit profile must target exact schema versions; wrong version = rejected at clearing | pacs.008.001.08, pacs.002.001.10, pacs.004.001.09, camt.054 — **unverified** | ⛔ |
| A2 | Transport: API (REST/ISO 20022 over HTTPS), MQ, or HKICL gateway box? Sync request/response or async callback for pacs.002? | Determines whether outward "await clearing" is an HTTP response or an out-of-band inbound message → drives the durable `Recv` design | Async: pacs.002 arrives as a separate inbound message | ⛔ |
| A3 | mTLS / message signing / encryption requirements and key rotation cadence? | KMS/CMK design, ingress mTLS, signing in the ISO toolkit | mTLS + message-level signature | ⛔ |
| A4 | Are we a **direct** FPS participant or via a **sponsor/indirect** arrangement? | Changes who owns the clearing relationship, settlement account, and SLAs | Direct participant | ⛔ |

## B. Outward — submit & clearing response (drives §4 of architecture)

| # | Question | Why it matters | Working assumption | Status |
|---|----------|----------------|--------------------|--------|
| B1 | **pacs.008 dedupe window** at HKICL — over what id (`MsgId`? `TxId`? `EndToEndId`? UETR?) and for how long are resends deduplicated? | Our retry horizon must sit **inside** this window, else a resend = double submission. This is the single most important external fact for outward correctness | Dedupe on `TxId`; window ≥ our max retry horizon — **unverified** | ⛔ |
| B2 | Is **pacs.028** (FI to FI Payment Status Request) supported for status query after a clearing timeout? If not, what is the substitute (camt? portal? manual)? | The entire `INDETERMINATE` resolution path (do NOT auto-refund on timeout) depends on a way to ask "did it settle?" | pacs.028 supported | ⛔ |
| B3 | What is the **maximum time** to receive pacs.002 after pacs.008 (P99 and hard ceiling)? | Sets the outward `RecvWithTimeout` durable timer and the boundary of the INDETERMINATE window | unknown | ⛔ |
| B4 | Settlement **finality** semantics: once pacs.002 ACCP/ACSC is received, is the credit irrevocable? Any post-finality clawback? | Determines whether `finalizeLedger` is truly terminal or reversible | ACSC = final, irrevocable | ⛔ |
| B5 | Full **reason-code** set for pacs.002 RJCT and their retry-eligibility (transient vs terminal)? | The risk/compensation logic maps each code to retry vs decline vs return | ISO ExternalStatusReason set | ⚠️ |

## C. Inward — receive & respond (drives §5; the tight-window SLA)

| # | Question | Why it matters | Working assumption | Status |
|---|----------|----------------|--------------------|--------|
| C1 | **Inward response window**: max time HKICL allows for our pacs.002 after receiving pacs.008? P99 target vs hard timeout vs penalty? | THE latency budget for the synchronous Decision workflow (resolve + postability + screening + respond). All inward NFRs derive from this number | ~ a few seconds, hard ceiling — **unverified** | ⛔ |
| C2 | On **our** failure to respond in window: does HKICL auto-reject, retransmit, or treat as accepted? | Determines failure-mode of the lane and whether a slow screening = auto-reject or stuck funds | Auto-reject after timeout | ⛔ |
| C3 | **Retransmit** behaviour: identical bytes? same `UETR`/`MsgId`? how many times, what interval? | Inward dedupe key + the byte-equality recheck on retransmit (§5) depend on this | Identical payload, same UETR, bounded resends | ⛔ |
| C4 | Is **ACCP-into-HOLD** (accept to clearing, credit to a suspense account pending screening) permitted by HKMA, or must screening complete before ACCP? | Decides whether the "screening timeout → ACCP-into-HOLD" policy is legal, or we must RJCT | HKMA permits accept-then-screen with funds held | ⛔ |
| C5 | Allowed **RJCT reason codes** for inward (account closed AC04, blocked AC06, currency AM03, etc.) and any HKMA-mandated ones? | Postability + reason-code mapping in Decision step 1 | ISO External codes | ⚠️ |
| C6 | **pacs.004 (return)** rules: time limit to return a settled inward credit, eligible reasons, who bears FX/fees? | The inward `ReturnWF` path after a settlement failure post-ACCP | Return within T, limited reasons | ⛔ |

## D. Currency, value, cutoffs

| # | Question | Working assumption | Status |
|---|----------|--------------------|--------|
| D1 | Both **HKD and CNY (CNH)** in scope for v1, or HKD-only first? | HKD + CNY | ⚠️ |
| D2 | CNY clearing: same FPS rail/cutoffs as HKD, or separate windows/holidays? | Separate cutoffs — **unverified** | ⚠️ |
| D3 | Min/max amount per transaction, daily/velocity limits imposed by FPS itself (vs our own limits)? | unknown | ⚠️ |
| D4 | Decimal/rounding rules per currency (HKD 2dp, CNY 2dp) and amount field constraints? | 2dp both; `numeric(20,4)` internal | ⚠️ |

## E. Addressing / proxy

| # | Question | Working assumption | Status |
|---|----------|--------------------|--------|
| E1 | Proxy types supported (mobile / email / FPS-ID) and the **Addressing service** resolution API + latency? | All three; resolve fresh-at-submit | ⚠️ |
| E2 | Proxy resolution **freshness/caching** rules — are we allowed to cache a binding, and for how long? | No durable cache without TTL/revalidation | ⚠️ |
| E3 | Confirmation-of-Payee / name-check obligation on outward? | unknown | ⚠️ |

## F. Reconciliation & settlement

| # | Question | Working assumption | Status |
|---|----------|--------------------|--------|
| F1 | **camt** statement cadence (intraday camt.052? EOD camt.053? camt.054 advices?) and delivery channel? | Intraday camt.052 + EOD camt.053 — **unverified** | ⛔ |
| F2 | Settlement model: real-time gross, deferred net, prefunded settlement account? When does our settlement account actually move? | Prefunded / DvP — unknown | ⛔ |
| F3 | The **authoritative key** for 3-way tie-out (UETR? clearing ref?) present on both pacs and camt? | UETR end-to-end | ⛔ |
| F4 | Dispute / exception / investigation channel and SLA with HKICL ops? | unknown | ⚠️ |

## G. Regulatory / residency / audit (HKMA)

| # | Question | Working assumption | Status |
|---|----------|--------------------|--------|
| G1 | **Data residency**: must all FPS clearing data (raw payloads, message ids, settlement state) remain in HK / specific jurisdictions? Cloud region constraints? | All regulated data in HKMA-acceptable region; no multi-tenant control plane | ⛔ |
| G2 | **Record retention** period for ISO payloads & audit (years)? Tamper-evidence / WORM requirement? | ≥7 years, WORM-anchored | ⚠️ |
| G3 | AML/sanction screening: mandated lists, screening-before-credit obligation, SAR/STR reporting hooks? | Screen before available-balance credit | ⛔ |
| G4 | Mandated availability / RTO / RPO and incident-reporting thresholds for a payment rail? | RPO~0 money path; RTO target TBD | ⛔ |
| G5 | Certification / conformance testing required before production (HKICL test harness, sign-off gates)? | Conformance suite required | ⛔ |

---

## Build-blocker summary (must answer before code is trusted)

The architecture's most load-bearing assumptions, in priority order:

1. **B1** pacs.008 dedupe key + window — *outward double-spend safety.*
2. **C1 / C2** inward response window + miss behaviour — *the entire inward latency budget.*
3. **B2** pacs.028 (or substitute) — *the no-auto-refund-on-timeout rule is unbuildable without it.*
4. **C3 / C4** retransmit semantics + accept-then-screen legality — *inward idempotency + screening-timeout policy.*
5. **G1 / G3** residency + screening-before-credit — *engine choice (DBOS vs cloud) + flow correctness.*
6. **A1 / A2** message versions + transport — *everything serializes/awaits against these.*

> Until B1, C1, C2, B2 are confirmed, the factory may generate code against the **working assumptions** above, but the generated artifacts MUST carry a `// CONTRACT-ASSUMPTION(B1): ...` marker so the audit stage and reconciliation tests can flag them. No assumption-marked money-moving path goes to production unreviewed.
