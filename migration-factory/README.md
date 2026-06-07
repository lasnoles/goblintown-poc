# Migration Factory — `specextract`

Phase-1 comprehension scaffold for the Java-migration design
(`../docs/java-migration-factory-design.md`). Given a Java repo + k8s ConfigMaps +
DB table details, it puts the ingestion + extraction pipeline in place and emits
typed spec artifacts.

**Self-contained Go module, stdlib-only** — `go build` with no network. The heavy
deterministic analyzers (Semgrep/jQAssistant/CodeQL) and the LLM synthesis are
behind interfaces you plug in; it runs fully offline with sensible defaults.

## Inputs you provide

| Input | Format | How to get it |
|-------|--------|---------------|
| Java repo | directory path | the source checkout |
| k8s ConfigMaps | JSON file(s) | `kubectl get configmap NAME -o json` (single or `List`) |
| DB table details | JSON array of `Table` | export schema + **representative + edge rule rows** (see below) |

DB JSON shape:
```json
[{"name":"fee_rules","columns":[{"name":"country","type":"varchar"}],
  "rule_rows":[{"country":"HK","pct":"1.5"},{"country":"SG","pct":"2.0"}]}]
```
Include the rows that *drive* behavior — for a config/DB-rule estate the real spec
lives in this data.

## Run

```bash
# offline: deterministic facts only (no model, no external tools)
go run ./cmd/specextract -name billing-svc -repo ./repos/billing-svc \
  -configmaps cm.json -db tables.json -out ./out/billing-svc

# with the local Goblin for semantic synthesis + Semgrep for anti-patterns
go run ./cmd/specextract -name billing-svc -repo ./repos/billing-svc \
  -configmaps cm.json -db tables.json -out ./out/billing-svc \
  -synth ollama -ollama http://localhost:11434 -model qwen3-coder:30b \
  -scanner semgrep -semgrep-config p/java
```

## Outputs (in `-out`)

- `spec-bundle.json` — everything
- `modules.json` — per-module `ModuleSpec` (rules traced to code/config/db)
- `anti-patterns.json` — findings (heuristic + scanner), all `needs-review`
- `characterization-seeds.json` — input→output seeds (bridge to Phase-2)

## What's real vs. pluggable

| Piece | State |
|-------|-------|
| ConfigMap / DB / repo ingestion | **implemented** (real) |
| config→code join, side-effect hints, anti-pattern heuristics | **implemented** (deterministic first pass) |
| `PatternScanner` (Semgrep impl + Noop) | Semgrep wired via exec; add CodeQL/jQAssistant behind the same port |
| `Synthesizer` (Ollama impl + Noop) | Ollama/OpenAI-compatible wired; grounds output in the facts |
| Structural call graph / dataflow | **port only** — wire jQAssistant→Neo4j or CodeQL here |

## What this is NOT

This is **comprehension only**. It does **not** verify behavior preservation —
that is the separate **Phase-2 equivalence harness** (characterization capture +
shadow/differential testing), which needs runtime traffic/logs. The seeds emitted
here are its inputs. Re-architecting without that harness is not safe for money
logic — see `../docs/LESSONS-LEARNED.md`.
