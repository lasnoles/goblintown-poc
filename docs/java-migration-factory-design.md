# Java Migration Factory — Architecture & Design

> A tailored adaptation of the **goblintown** multi-agent framework for one job: **reverse-engineer ~100 Java repos into the *real* spec, surface the anti-patterns, and re-architect — without losing behavior.**
>
> Optimized primary goal: **comprehension at scale.** The equivalence/regression layer is Phase 2 and *gates* every cutover (it is the safety net, not optional — see [LESSONS-LEARNED](LESSONS-LEARNED.md)).
>
> Status: **design only** (no code). It assumes you either extend goblintown's TS codebase or build this as a service; both are noted in §9.

---

## 1. Framing — what this is and is not

**Is:** an orchestration + artifact system that turns a large, undocumented Java estate into (a) a validated behavioral spec, (b) an anti-pattern inventory, and (c) a **characterization-test corpus** that later proves the re-architecture preserves behavior.

**Is not:** a way to skip regression testing. Re-architecting to remove anti-patterns is a *behavior-preserving transformation*; the only proof of preservation is behavioral comparison. This factory makes that proof **cheaper and more complete**, not unnecessary.

**The non-negotiable principle:** the comprehension phase must capture not just *what the code does* but *concrete input→output examples* (characterization seeds). Those seeds are unrecoverable later and become the Phase-2 equivalence corpus. **Comprehension and verification are one pipeline, executed in two phases.**

---

## 2. What we borrow from goblintown, and the one thing we change

| goblintown role | Migration-Factory role | Change |
|---|---|---|
| Planner (DAG) | **Estate Planner** — builds the cross-repo dependency DAG; schedules comprehension in dependency order | reuse |
| Raccoon (context) | **Repo + Data Scavenger** — ingests code **and config rows / DB rule tables / traffic logs** | **extended: data, not just code** |
| Goblin pack (workers) | **Spec Extractors** — parallel per-module behavioral-spec + characterization-seed extraction | reuse |
| Gremlin (adversarial) | **Anti-pattern Hunter** — hardcoded-config rules, over-engineered services, cache/Kafka misuse, hidden behaviors | retargeted |
| Troll (review) | **⚡ Equivalence Gate** — deterministic differential/shadow harness (legacy vs new, diff outputs) | **replaced: real verification, not an LLM verdict** |
| Ogre (heavy reasoning) | **Re-Architect** — Claude, for hard modules and the target design | reuse |
| Pigeon/Scribe (artifacts) | **Cartographer** — typed artifacts: spec, anti-patterns, characterization seeds, cross-repo map, open questions | reuse |
| Hoard / federation / memory | **Estate Memory** — content-addressed, accumulates across runs and repo teams | reuse (key at 100-repo scale) |

**The single most important change:** goblintown's Troll is an LLM verdict (`troll-review.ts` → `{passed: boolean}` from a model, no compile/test/execute). For money logic that is plausibility, not correctness. We replace it with a **deterministic equivalence gate** (Phase 2). Everything else of goblintown's design — parallel packs, planner DAG, typed artifacts, memory/federation — is genuinely well-suited to a 100-repo sweep and is kept.

---

## 3. Phased workflow

```
Phase 0  Inventory        enumerate repos, classify, map dependencies, locate data sources
Phase 1  COMPREHENSION    extract real spec + anti-patterns + characterization seeds   ← PRIMARY
Phase 2  Equivalence      build characterization corpus + shadow/diff harness          ← the safety net
Phase 3  Re-architecture  redesign off the spec; migrate module-by-module
Phase 4  Cutover          shadow-run, diff, reconcile, switch — gated by Phase 2
```

Phases 1 and 2 overlap deliberately: Phase 1 *captures* the seeds, Phase 2 *operationalizes* them into a running diff harness.

---

## 4. Phase 1 — Comprehension at scale (the focus)

### 4.1 Inventory & the dependency DAG (Estate Planner)

- Enumerate all repos; classify each (service vs library vs batch; Java/Spring version; build system).
- Build the **cross-repo edge graph**: sync call chains (REST/gRPC), **Kafka topics** (producer→topic→consumer), **shared DB schemas/tables**, shared libraries, feature-flag dependencies.
- This graph *is* the planner DAG: comprehend leaf dependencies first, work up. It also immediately exposes structural anti-patterns (distributed monolith = dense sync coupling; dual-write = same table written by N services).

### 4.2 The data-ingestion rule (Repo + Data Scavenger)

**The real spec lives in the data, not only the code.** For each module the Scavenger pulls:
- source code,
- **config** (Spring `application.yml`/properties, profiles per country/env),
- **DB rule tables** (schema + representative + edge-case rows — the rows that *drive* the `if (config.get(x))` branches),
- **feature flags / toggles**,
- **traffic logs** (request/response samples) where available — the richest source of characterization seeds.

Skipping config/DB ingestion yields a plausible-but-incomplete spec and the country edge cases "nobody knows" are lost.

### 4.3 Parallel extraction (Spec Extractors / Goblin pack)

Per module, agents emit a typed **ModuleSpec** (schema in §5). They extract:
- entry points and their contracts,
- **business rules** — each tagged with its *source* (code location **or** the config/DB reference) and the *data values* that drive it,
- **side effects** — DB writes, Kafka publishes, cache reads/writes, downstream calls (this is where cache/Kafka misuse surfaces),
- state machines, idempotency behavior, error/timeout handling,
- **characterization seeds** — concrete input→output pairs derived from existing tests, logs, and the data rows.

Model routing (per [LESSONS-LEARNED](LESSONS-LEARNED.md)): the **local model** drafts the per-file reading/summary (high volume, reviewable); **Claude** does cross-module synthesis, ambiguous-rule judgment, and anti-pattern calls. Reading is cheap → lean local; judgment is dear → Claude.

### 4.4 Cross-repo synthesis & dedup (Cartographer)

The same rule is implemented five ways across countries; the canonical spec must be reconstructed from the drift. The Cartographer merges per-module specs into a **consolidated domain spec**, marking: canonical-vs-variant, confidence level, and **open questions** routed to humans. At 100-repo scale this is where goblintown's **memory/federation/hoard** earns its place — findings accumulate and de-duplicate instead of being re-derived.

### 4.5 Anti-pattern Hunter (Gremlin)

Adversarial pass that flags, with evidence and risk:
- **Hardcoded rules in config/DB** — business logic driven by data; flagged because it both *hides* the spec and is *dangerous to "clean up"* (the data encodes undocumented behavior). Output: the rule + the data that drives it + a characterization seed per branch.
- **Over-engineered microservices** — pass-through services, chatty synchronous chains, shared-DB coupling (distributed monolith), services that should be a library/module.
- **Cache misuse** — caching mutable money state, missing invalidation, cache-as-source-of-truth, stampede risk.
- **Kafka misuse** — Kafka used for request/reply RPC, non-idempotent consumers, ordering assumptions, dual-write (DB + Kafka without outbox).

### 4.6 Human-in-the-loop

The factory does not replace domain experts; it **targets** them. Instead of "understand 100 repos," they get: "here are 2,000 extracted rules; 180 are low-confidence/ambiguous; confirm or correct these." That is the achievable acceleration.

---

## 5. Artifact schema (typed outputs — the Cartographer's product)

```
ModuleSpec {
  repo, module
  entrypoints: [{ name, contract }]
  rules: [{ id, description,
            source: { kind: "code"|"config"|"db", ref },   // WHERE it lives
            drivingData: [...],                              // the values that fire it
            confidence: 0..1 }]
  sideEffects: [{ kind: "db-write"|"kafka-publish"|"cache"|"downstream", detail }]
  stateMachine, idempotency, errorHandling
  openQuestions: [ ... ]
}
AntiPatternFinding { kind, location, evidence, risk, suggestedTarget }
CharacterizationSeed { input, observedOutput, source: "test"|"log"|"data", moduleRef }
CrossRepoEdge { from, to, kind: "sync-call"|"kafka-topic"|"shared-db"|"shared-lib" }
```

`CharacterizationSeed` is the bridge to Phase 2 — capture it during comprehension or it's gone.

---

## 6. Phase 2 — the Equivalence Gate (the safety net, summarized)

Even though comprehension is the primary goal, the design only *works* because Phase 1 feeds this:

1. **Characterization corpus** — the seeds (+ replayed production traffic) become a behavioral test suite that pins the legacy's *actual* behavior, including undocumented edge cases.
2. **Differential / shadow harness** — run legacy and re-architected side-by-side on the corpus and on mirrored live traffic; **diff outputs**; reconcile every divergence before cutover. This is deterministic — it *compares behavior*, it does not ask a model's opinion.

This replaces goblintown's LLM Troll. goblintown's `shell.run` hook *could* invoke such a harness, but it is not built-in — it is the part you must build, and it is where reliability comes from.

---

## 7. Model routing (local vs Claude)

| Work | Model | Why |
|---|---|---|
| Per-file reading / structural summary (bulk) | Local (Qwen3-Coder-30B) | High volume, reviewable, cheap |
| Cross-module synthesis, canonical-rule judgment | Claude | Reasoning the local model gets wrong |
| Anti-pattern calls (esp. money/cache/Kafka) | Claude | High-stakes judgment |
| Re-architecture of hard modules | Claude (Ogre) | Design quality |
| Characterization-seed extraction from tests/logs | Local, Claude spot-checks | Mostly mechanical |
| Equivalence verdict | **Neither — deterministic diff** | Behavior, not opinion |

---

## 8. What it solves / does not solve

**Solves:** the "no one knows the whole picture" problem (a validated, evidence-linked spec across 100 repos + their data); a prioritized anti-pattern inventory; a characterization corpus that makes regression testing thorough and cheap.

**Does NOT solve:** it does not let you migrate without behavioral testing; it does not read the spec out of code alone (data ingestion required); it does not make an LLM's "passed" a substitute for a diff. These are the failure modes that cause the very incidents you're escaping.

---

## 9. Build options (how this relates to goblintown and the existing factory)

1. **Extend goblintown (TS):** keep its packs/planner/memory/federation; add (a) the data-ingestion scavenger, (b) Java comprehension prompts/artifacts, (c) a real differential-test verifier wired through `shell.run`. Largest effort; most reuse of a real product.
2. **Build fresh around the artifact schema (§5):** orchestrate with goblintown's role pattern but your own runner; reuse the deterministic-gate idea from this repo's `factory/`.
3. **Hybrid (recommended path to start):** use goblintown as-is for the Phase-1 comprehension sweep (it's strong there today), and build the Phase-2 equivalence harness as a separate deterministic service — because that is the part no existing tool gives you and the part that makes the migration trustworthy.

---

## 10. Success metrics

- **Spec coverage:** % of modules with a confidence-scored ModuleSpec; % of rules traced to code *and* data.
- **Characterization coverage:** seeds per module; % of legacy code paths exercised by the corpus.
- **Anti-pattern inventory:** count by kind, with risk ranking.
- **Equivalence at cutover:** divergence rate on shadow traffic → target zero unreconciled diffs before switch.
- **Human effort:** ratio of auto-extracted vs human-confirmed rules (the acceleration metric).
