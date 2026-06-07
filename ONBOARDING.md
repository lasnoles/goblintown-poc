# Onboarding / Handover — goblinetown payment-migration evaluation

> **For the next Claude session (new machine).** Read this first, then `docs/LESSONS-LEARNED.md`. As of 2026-06-08.
>
> **What this project is:** an *evaluation* of whether the "goblinetown" pattern (a local model as code generator + Claude as adversarial auditor) plus agentic tooling can help build and migrate a large payment system. It is **not** production code — it's a working evaluation with real, tested artifacts.

---

## 1. The real-world goal (the "why")

The user runs a payment platform: **30+ country payment lanes, ~2000 staff, Java microservices + self-managed Kafka.** Current pain: rules are configured per-country in **config/DB** and shared services, so every change causes cross-country production incidents ("no one knows the whole picture"). They want to **migrate to a new system in ~18 months using agentic programming**, Go-preferred, and make it world-class.

This repo explored that in two threads:
1. **Greenfield build** of one reference lane — **Hong Kong FPS** (Faster Payment System), outward + inward — via a "migration factory" (local model generates → gates → Claude audits).
2. **Migration tooling** — a scaffold to reverse-engineer the existing Java estate into a spec.

---

## 2. Environment setup (new machine)

```bash
# Go (>=1.26) — verify
go version

# Ollama — use the CASK, not the brew formula (formula ships a broken runner on Apple Silicon)
brew install --cask ollama-app

# Start the server TUNED (the bare default wastes memory; 32GB Mac):
OLLAMA_FLASH_ATTENTION=1 OLLAMA_KV_CACHE_TYPE=q8_0 OLLAMA_CONTEXT_LENGTH=32768 ollama serve
# make persistent: launchctl setenv OLLAMA_FLASH_ATTENTION 1  (etc.), then relaunch Ollama.app

# Pull the Goblin model (~18GB, MoE 3B-active, needs ~32GB RAM)
ollama pull qwen3-coder:30b           # fallback for <32GB: qwen2.5-coder:14b or :7b

# goimports (the factory uses it for mechanical import repair)
go install golang.org/x/tools/cmd/goimports@latest   # lands in $(go env GOPATH)/bin

# sanity check the model answers on the OpenAI-compatible endpoint
curl -s http://localhost:11434/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model":"qwen3-coder:30b","stream":false,"messages":[{"role":"user","content":"say: ready"}]}'
```

Hardware this was validated on: Apple M5, 32 GB. The 30B fits with the tuned flags (~20 GB resident, leaves room for `go build`/`test`).

---

## 3. Repo map

**Two Go modules** (the nested one is excluded from the root's `go build ./...`):

```
goblinetown/                         # module: github.com/goblinetown/payment-engine
  README.md                          # how to run the factory
  ONBOARDING.md                      # this file
  go.mod
  docs/
    hk-fps-lane-architecture.md      # the binding architecture (DBOS durable execution, isolation)
    hk-fps-requirement-spec.md       # testable requirements (R-*), the factory's input spec
    hkicl-contract-questionnaire.md  # EXTERNAL facts to confirm with HKICL/HKMA (build blockers)
    qwen3-coder-evaluation.md        # capability analysis of the local model across CMP-1..7
    java-migration-factory-design.md # design for reverse-engineering 100 Java repos
    LESSONS-LEARNED.md               # READ THIS — running log of hard-won lessons
    infra/schemas.md (under infra/)
  factory/                           # the payment-codegen factory (Go CLI)
    main.go                          # spec -> local-model gen -> gates(build/vet/isolation/test) -> critic packet
    specs/cmp-*.json                 # 7 component specs (the factory's units of work)
    out/                             # critic packets from runs
  kernel/contracts.go                # stable kernel seam: Ledger(tx-aware), Idempotency, ISO20022, Reconciler, Tx
  lane/durable/durable.go            # durable-execution wrapper (DBOS abstraction + FSM-fallback seam)
  lane/hkfps/                        # the HK-FPS lane components (see status table)
  ingress/                           # early generic idempotent-ingress demo (CMP-0-ish, kept)
  migration-factory/                 # module: github.com/goblinetown/migration-factory (Java comprehension)
    README.md
    specextract/{types,ingest,analyze,synth,pipeline}.go
    cmd/specextract/main.go
```

---

## 4. How to run things

**Payment factory (generate a component with the local model, then audit):**
```bash
go run ./factory -spec factory/specs/cmp-4-inward-ingress.json
# flags: -model (default qwen3-coder:30b), -max-repair, -ollama, -scanner, -synth not here (that's specextract)
# NOTE: re-running OVERWRITES the component's outFile — don't run on a hand-hardened file.
```

**Java spec-extractor (comprehension scaffold):**
```bash
cd migration-factory
go run ./cmd/specextract -name svc -repo /path/to/java-repo \
  -configmaps cm.json -db tables.json -out ./out/svc            # offline (noop)
# add: -synth ollama -model qwen3-coder:30b  and  -scanner semgrep  to enable those layers
```

**Verify everything builds/tests:**
```bash
go build ./... && go vet ./... && go test -race ./...        # payment-engine
go -C migration-factory build ./...                          # migration-factory
```

---

## 5. Key decisions already made (don't re-litigate without reason)

- **Durable-execution engine = DBOS on the lane's own Postgres**, NOT Temporal (self-hosted Temporal re-imports the ops burden they're fleeing; Temporal Cloud breaks HK data residency). DBOS rides the Postgres already needed → kills the dual-write at the money boundary. Risk: DBOS Go SDK is young → a hand-rolled **FSM fallback** behind the `durable.Runtime` interface is the mitigation. See `docs/hk-fps-lane-architecture.md`.
- **Isolation over reuse** — per country×product process, own DB, rules as versioned code, never shared runtime config. This is the fix for the "reuse-by-config → cross-country incidents" root cause.
- **Tiered model routing** (the token economics): handlers/simple services → local-first; workflow scaffolds → local-first but **mandatory Claude audit**; hardest money workflows → **Claude writes directly**. Break-even ≈ 30% rewrite rate.
- **Gates prove compilability + isolation, NEVER correctness.** Every green factory run is "ready for audit," not "done."

---

## 6. Component status (the HK-FPS lane)

| Component | File | Status |
|-----------|------|--------|
| CMP-1 intake | `lane/hkfps/outward/intake.go` | ✅ hardened + `-race` tests |
| CMP-2 outward workflow | `lane/hkfps/outward/transferwf/` | ✅ hardened + tests |
| CMP-3 clearing resolver | `lane/hkfps/outward/clearing/` | ⚠️ builds; **faked durable step** flagged (query runs inline) — light fix pending |
| CMP-4 inward ingress | `lane/hkfps/inward/ingress/` | ✅ hardened + tests |
| CMP-5 inward decision | `lane/hkfps/inward/decision/` | ✅ **Claude-written** (model failed 6/6) + tests |
| CMP-6 inward settlement | `lane/hkfps/inward/settlement/` | ✅ hardened + tests |
| CMP-7 recon | `lane/hkfps/recon/` | ✅ correct as generated |

All build / vet / `-race` pass.

---

## 7. Open threads / suggested next steps

**Payment build:**
1. **Answer the HKICL contract blockers** (`docs/hkicl-contract-questionnaire.md` §B1, C1, C2, B2) — outward dedupe window, inward response window + miss behavior, pacs.028 support. The timeout/return correctness depends on these external facts.
2. **Build the FSM-fallback `durable.Runtime` driver** to de-risk the DBOS Go SDK (the #1 architecture risk).
3. **Light-fix CMP-3** (move the pacs.028 query into a real `wctx.Step`).

**Migration tooling:**
4. **Wire a real analyzer** into `migration-factory` `PatternScanner` (jQAssistant→Neo4j or CodeQL) to populate `CrossRepoEdge`s (cross-repo call graph). Tool guidance is in `docs/java-migration-factory-design.md` and the chat history.
5. **Scaffold Phase-2: the equivalence harness** — characterization capture (from traffic/logs) + shadow/differential testing. This is the safety net and does NOT yet exist. `migration-factory` emits `characterization-seeds.json` as its input.

---

## 8. Non-negotiables the next session MUST respect

- **Money-moving code is audited/written by Claude, never shipped on a local-model "looks right."** We proved even Qwen3-30B emits compiler-invisible money bugs (e.g. `string(rune(amount))`, infinite-retry-on-terminal-error). Gates + LLM-judge ≠ correct.
- **Re-architecting to remove anti-patterns is behavior-preserving → equivalence testing is mandatory.** No agentic tool lets you skip regression/characterization/shadow testing for money logic. The realistic win is faster, more complete testing — not skipped testing.
- **For config/DB-driven rules, the real spec lives in the DATA.** Reverse-engineering code alone is incomplete; ingest config rows + DB rule tables + (ideally) traffic.
- **Convention:** new lessons go in `docs/LESSONS-LEARNED.md` (newest-first, terse bullet). Append as you learn.

---

## 9. Fastest orientation for the new session

1. Read this file + `docs/LESSONS-LEARNED.md`.
2. Skim `docs/hk-fps-lane-architecture.md` (the decisions) and `docs/qwen3-coder-evaluation.md` (what the local model can/can't do).
3. Run the build/test commands in §4 to confirm the environment.
4. Pick a thread from §7.
