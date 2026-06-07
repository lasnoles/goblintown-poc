# Goblinetown Migration Factory

A spec-driven code factory that implements the `skill.md` dual-engine pattern:

- **The Goblin** — a local model (Qwen2.5-Coder via Ollama) generates Go from a component spec. Free, fast, runs on your machine.
- **The Gates** — `go build` / `go vet` / isolation / `go test` mechanically verify the output. The factory auto-repairs by feeding gate errors back to the Goblin.
- **The Gremlin/Troll** — *you* (or Claude) audit the gate-passing code for the bugs the gates can't see. The factory hands you a `critic-packet.json` to drive that review.

> The factory generates and gate-checks code automatically. It does **not** replace human/Claude review of money-moving logic — that's the final, manual step.

---

## 1. Prerequisites

| Tool | Why | Check |
|------|-----|-------|
| **Go** ≥ 1.26 | builds the factory + runs gates | `go version` |
| **Ollama** | runs the local Goblin model | `ollama --version` |
| **qwen3-coder:30b** | the Goblin model (~18 GB, MoE 3B-active; needs ~32 GB RAM) | `ollama list` |

### Install Ollama (macOS, Apple Silicon)

⚠️ **Use the official app cask, not the `ollama` formula.** On Apple Silicon the Homebrew *formula* ships a build missing the `llama-server` runner (you'll get `llama-server binary not found`). The cask bundles the correct native runner:

```bash
brew install --cask ollama-app
```

(Other platforms: download from <https://ollama.com/download>.)

### Start the server and pull the model

```bash
# start the Ollama server. On a 32 GB Mac, trim memory for the 30B with these flags:
OLLAMA_FLASH_ATTENTION=1 OLLAMA_KV_CACHE_TYPE=q8_0 ollama serve

# in another terminal: pull the Goblin (~18 GB, one time)
ollama pull qwen3-coder:30b

# verify it answers on the OpenAI-compatible endpoint the factory uses
curl -s http://localhost:11434/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"qwen3-coder:30b","stream":false,"messages":[{"role":"user","content":"say: ready"}]}' \
  | python3 -c "import sys,json;print(json.load(sys.stdin)['choices'][0]['message']['content'])"
```

> **Model choice:** `qwen3-coder:30b` (Qwen3-Coder-30B-A3B) is the default — a Mixture-of-Experts model (~30 B total, ~3 B active per token), so it's fast despite its size and fits a 32 GB Mac. It fixed bugs the older 7 B couldn't and self-corrects across repair attempts. On <32 GB RAM, fall back to `-model qwen2.5-coder:14b` (~9 GB) or `:7b` (~4.7 GB).

### Make the tuning persistent

The `OLLAMA_*` flags above only apply to the server process you launch with them. To keep them across reboots / menubar-app launches, set them as persistent env and restart Ollama:

```bash
launchctl setenv OLLAMA_FLASH_ATTENTION 1
launchctl setenv OLLAMA_KV_CACHE_TYPE q8_0
launchctl setenv OLLAMA_CONTEXT_LENGTH 32768
# then quit & reopen Ollama.app, or restart `ollama serve`
```

Why it matters: `flash-attention` + `q8_0` KV cache roughly halved the 30B's KV-cache memory (3072 → 1632 MiB) — headroom the factory needs because it runs `go build`/`test` while the model is resident. And `OLLAMA_CONTEXT_LENGTH=32768` avoids the low default (as small as 4096) that silently truncates long prompts and makes models stall mid-task.

If that prints a reply, the Goblin is online.

> **PATH note:** if `go` or `ollama` aren't found, add them, e.g.
> `export PATH=$PATH:/Users/JiaojiaoWu/.local/go/bin` and use `/usr/local/bin/ollama`.

---

## 2. Run the factory

From the **module root** (`goblinetown/`, where `go.mod` lives):

```bash
go run ./factory -spec factory/specs/cmp-1-outward-intake.json
```

That's it. You'll see the Goblin generate, the gates run, and (if needed) auto-repair:

```
=== Goblinetown Factory :: CMP-1 Outward intake handler ===
target: lane/hkfps/outward/intake.go  package: outward

--- Goblin generation attempt 1/5 ---
wrote 2581 bytes
  build: ok
  vet: ok
  ISOLATION FAIL: forbidden ...
✗ gates failed; feeding errors back to the Goblin

--- Goblin generation attempt 2/5 ---
wrote 2543 bytes
  build: ok
  vet: ok
  isolation: ok
  test: (none yet)
✅ all gates passed on attempt 2

=== Factory result: gatesPassed=true attempts=2 ===
critic packet -> factory/out/CMP-1-Outward-intake-handler.critic-packet.json
```

**Outputs:**
- the generated Go file at the spec's `outFile` (e.g. `lane/hkfps/outward/intake.go`)
- a `factory/out/<name>.critic-packet.json` listing what passed and what to review

Exit code is `0` if gates passed, `1` if they never did (escalate to a manual rewrite).

---

## 3. Flags

| Flag | Default | Meaning |
|------|---------|---------|
| `-spec` | *(required)* | path to the component spec JSON |
| `-model` | `qwen3-coder:30b` | the Goblin model (any Ollama model) |
| `-ollama` | `http://localhost:11434` | Ollama base URL |
| `-max-repair` | `4` | max auto-repair attempts (total tries = this + 1) |
| `-root` | `.` | module root (where `go.mod` is) |

Example with a bigger model and more repair attempts:

```bash
go run ./factory -spec factory/specs/cmp-1-outward-intake.json -model qwen2.5-coder:14b -max-repair 6   # smaller fallback for <32 GB RAM
```

---

## 4. The spec file format

A component spec is plain JSON. See `factory/specs/cmp-1-outward-intake.json` for a full example. Fields:

```jsonc
{
  "name": "CMP-1 Outward intake handler",        // display name
  "package": "outward",                           // Go package of the generated file
  "outFile": "lane/hkfps/outward/intake.go",      // where to write it (relative to -root)
  "does": "one-paragraph description of behaviour",
  "allowedImports": [                             // the Goblin is told to use ONLY these
    "context", "net/http", "time",
    "github.com/goblinetown/payment-engine/kernel",
    "github.com/goblinetown/payment-engine/lane/durable"
  ],
  "forbiddenImports": ["dbos", "temporal"],       // GATE: must not appear in the import block
  "forbiddenCalls":   [".Reserve(", ".Credit("],  // GATE: substrings that must not appear anywhere
  "forbiddenRefs":    ["kernel.Ledger"],          // GATE: type refs that must not appear anywhere
  "contractFiles": [                              // sources fed to the model so it codes against real interfaces
    "kernel/contracts.go", "lane/durable/durable.go"
  ],
  "accepts": ["R-NFR-1", "R-OUT-1"],              // requirement IDs this satisfies (for the critic packet)
  "guidance": "precise, step-by-step instructions — the more exact, the fewer repair rounds"
}
```

**Tips for good specs:**
- The `guidance` field does the heavy lifting. Spell out struct names, field json tags, exact method signatures to call, and error-handling rules. A 7B model needs precision.
- `forbiddenCalls` is a blunt substring match — be careful it doesn't collide with a *legitimate* call (e.g. `.Release(` matches both `Ledger.Release` and `IdempotencyStore.Release`). Prefer `forbiddenRefs` (e.g. `kernel.Ledger`) to express "this component must not touch the ledger."
- If a `*_test.go` already exists in the target package, the `test -race` gate runs automatically.

---

## 5. Add your own component

1. Write `factory/specs/cmp-N-something.json` (copy CMP-1 and edit).
2. Run `go run ./factory -spec factory/specs/cmp-N-something.json`.
3. Read the generated file and the `critic-packet.json`.
4. **Audit it** — especially anything that moves money — and harden as needed. (In this repo, that hardening step was done by Claude; see `lane/hkfps/outward/intake.go` for what a hardened result looks like, plus its `intake_test.go`.)

---

## 6. Troubleshooting

| Symptom | Fix |
|---------|-----|
| `goblin call failed: ... connection refused` | Ollama isn't running → `ollama serve` |
| `ollama: model ... not found` | `ollama pull qwen3-coder:30b` |
| `llama-server binary not found` | You installed the brew *formula*; remove it and `brew install --cask ollama-app` |
| Gates never pass (exit 1) | Make `guidance` more precise, raise `-max-repair`, or try a larger `-model`. Some components need a human/Claude rewrite. |
| First call is slow (~30s) | Cold model load. `ollama ps` shows it once loaded; subsequent calls are faster. |
| Generated file clobbered | Re-running the factory **overwrites** `outFile`. Don't re-run on a file you've hand-hardened. |

---

## 7. What this is (and isn't)

- ✅ It genuinely calls your **local** model — verify with `ollama ps` (shows the model loaded) and the Ollama server log (`POST /v1/chat/completions` entries).
- ✅ The orchestration is plain Go (`factory/main.go`): HTTP to Ollama + `os/exec` for gates + a repair loop. No external framework, no Claude harness dependency.
- ❌ It does **not** auto-audit. The Gremlin/Troll review is manual today. To make the loop fully autonomous, the audit stage would need to call an API (e.g. Claude) from within `main.go` — not yet implemented.
