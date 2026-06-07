# Qwen3-Coder-30B-A3B — Capability Evaluation (Goblinetown Factory)

> Date: 2026-06-07 · Hardware: Apple M5, 32 GB · Server: Ollama 0.30.6, flash-attention + q8_0 KV, 32K ctx
> Method: every component spec (CMP-1..7) run through `factory/main.go` (local-model generation → build/vet/isolation/test gates → audit). Each generated file was then read and audited by Claude against its spec's `accepts` and the architecture guardrails.

## Results

| Component | Type | Gates | Attempts | Audit verdict |
|-----------|------|-------|----------|---------------|
| CMP-1 intake | HTTP handler | ✅ | 2 | clean structure (1 bug, Claude-hardened) |
| CMP-2 outward workflow | durable wf | ✅ | 2 | 🟠 `string(rune(amount))` corrupts the amount |
| CMP-3 clearing resolver | wf helper | ✅ | 1 | 🟡 faked durable step (query runs inline); else correct |
| CMP-4 inward ingress | HTTP handler | ✅ | 2 | 🔴 dropped `idem.Release` → poisoned claim (gate-induced) |
| CMP-5 inward decision | durable wf (hard) | ❌ | **failed 6/6** | never compiled — tangled in own scaffolding |
| CMP-6 inward settlement | durable wf | ✅ | 2 | 🔴 terminal errors retry forever; buggy `parseInt64` |
| CMP-7 recon | service | ✅ | 1 | ✅ correct |

**6/7 compiled; only 2/6 correct.** Gate-pass rate (86%) wildly overstates usable output (~33%). On a payment rail the gates are a compile filter, not a quality signal.

## What it does well

1. **Boilerplate handlers & simple services** (CMP-1, CMP-4, CMP-7) — correct structure, 1–2 attempts, fast (CMP-7 one-shot in 18s).
2. **Contract adherence** — uses kernel/durable interfaces, threads the tx-aware ledger signature, correct idempotency-key naming. (Spec-tightening was decisive here.)
3. **Self-corrects mechanical errors** across repair attempts (unused imports, simple build fails) — the prior 7B could not.
4. **Workflow structure** — the closure pattern, real `wctx.Step` for main money steps, `Recv` at workflow level, the pacs.004 return *shape*. Gross structural bugs of the 7B are gone.
5. **Follows stated conventions** — `CONTRACT-ASSUMPTION` markers, status enums, fail-closed on store errors.

## What it does poorly (the boundary)

1. **Subtle semantics that pass the compiler — the core risk.** All green on build+vet:
   - CMP-2: `string(rune(amountMinor))` → sends `ၨ` not `4200`.
   - CMP-6: returns the error from a `RetryUntilSuccess` step on a *terminal* failure → retries forever; the pacs.004 return path is dead code.
   - CMP-6: hand-rolled `parseInt64` mishandles negatives (`"-5"` → `5`).
2. **Reinvents stdlib badly to dodge imports** — avoids `fmt`/`strconv`, hand-rolls buggy equivalents (the two bugs above). A linter-avoidance instinct, not correctness.
3. **Fakes durable steps** — labels logic `// STEP` but runs it inline, not inside `wctx.Step` (CMP-3 query, CMP-5 parse/screening). Breaks replay; would re-run AML screening on crash.
4. **Drops computed values to pass gates** — reason codes computed then commented out to dodge "declared and not used."
5. **Falls apart on the hardest multi-branch workflow** — CMP-5 failed all 6 attempts (unused `screeningCtx`/`reasonCode` it stubbed but couldn't resolve). **The same spec passed in an earlier eval run** → run-to-run variance: "it worked once" ≠ "it works."

## Meta-findings

- **The factory's own gate re-induced a money bug.** CMP-4 dropped `idem.Release` because its spec still listed `.Release(` in `forbiddenCalls` — the blunt-substring collision fixed for CMP-1 but never propagated. Spec/gate fixes must fan out to all specs.
- **Gate-pass ≠ correct, quantified:** 86% compiled, ~33% correct.

## Routing implication

| Tier (rewrite prob.) | Components | Strategy |
|---|---|---|
| Local-first, light review (`p`<0.3) | handlers (CMP-1, CMP-4), simple services (CMP-7) | Goblin writes, Claude skims |
| Local-first, **mandatory audit** (`p`≈0.3–0.6) | workflow scaffolds (CMP-2, CMP-3, CMP-6) | Goblin draft + reliably ~1 subtle bug → Claude *reviews* (not full rewrite) |
| **Claude-direct** (`p`>0.6) | hardest money workflows (CMP-5) | model can't reliably build it → Claude writes |

## Bottom line

Qwen3-Coder-30B-A3B is a capable **scaffolder**: structurally-sound drafts for ~70% of components, self-correcting on mechanical errors. It moves the Claude workload from "write everything" to "audit and fix subtle bugs" — real leverage. But it **cannot be trusted on semantic correctness** (compiler-invisible money bugs in most workflow components) and hits a hard ceiling on the most complex one. The Claude audit/rewrite tier on money paths is not optional.
