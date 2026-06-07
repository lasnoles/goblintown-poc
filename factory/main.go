// Command factory is the goblinetown migration factory: spec -> local-model
// codegen -> automated gates (with auto-repair) -> a "critic packet" for Claude.
//
// Division of labour (the whole point):
//   - THE GOBLIN  (local Qwen via Ollama): generates Go from a component spec and
//     auto-repairs against compiler/vet/isolation errors. Cheap, fast, zero API
//     tokens — this is the high-volume work across 30 lanes.
//   - THE GATES   (go build / vet / isolation / test): mechanical truth. A 7B
//     model is wrong often; the gates + repair loop turn "often wrong" into
//     "eventually compiles and respects the contracts".
//   - THE GREMLIN/TROLL (Claude): only sees code that already passed the gates,
//     and spends scarce reasoning on adversarial money-movement review. The
//     factory emits a critic-packet.json to drive that step.
//
// Usage:
//
//	go run ./factory -spec factory/specs/cmp-1-outward-intake.json
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// ComponentSpec is one factory unit (a CMP-* from the requirement spec).
type ComponentSpec struct {
	Name             string   `json:"name"`
	Package          string   `json:"package"`
	OutFile          string   `json:"outFile"`
	Does             string   `json:"does"`
	AllowedImports   []string `json:"allowedImports"`
	ForbiddenImports []string `json:"forbiddenImports"` // isolation: substrings that must NOT appear in imports
	ForbiddenCalls   []string `json:"forbiddenCalls"`   // e.g. ".Credit(" — no money on this path
	ForbiddenRefs    []string `json:"forbiddenRefs"`    // type refs that must NOT appear anywhere, e.g. "kernel.Ledger"
	ContractFiles    []string `json:"contractFiles"`    // contract sources to feed the model
	Accepts          []string `json:"accepts"`          // R-* satisfied
	Guidance         string   `json:"guidance"`         // precise instructions for the Goblin
}

// CriticPacket is what the factory hands to Claude for the adversarial audit.
type CriticPacket struct {
	Component    string    `json:"component"`
	OutFile      string    `json:"outFile"`
	Accepts      []string  `json:"accepts"`
	Attempts     int       `json:"attempts"`
	GatesPassed  bool      `json:"gatesPassed"`
	GateLog      []string  `json:"gateLog"`
	GeneratedBy  string    `json:"generatedBy"`
	ReviewFocus  []string  `json:"reviewFocus"`
	GeneratedAt  string    `json:"generatedAt"`
}

func main() {
	specPath := flag.String("spec", "", "path to component spec JSON")
	model := flag.String("model", "qwen3-coder:30b", "Ollama model (the Goblin)")
	ollama := flag.String("ollama", "http://localhost:11434", "Ollama base URL")
	maxRepair := flag.Int("max-repair", 4, "max auto-repair attempts")
	root := flag.String("root", ".", "module root")
	flag.Parse()

	if *specPath == "" {
		fail("missing -spec")
	}
	spec := loadSpec(*specPath)
	fmt.Printf("=== Goblinetown Factory :: %s ===\n", spec.Name)
	fmt.Printf("target: %s  package: %s\n", spec.OutFile, spec.Package)

	contracts := readContracts(*root, spec.ContractFiles)
	outAbs := filepath.Join(*root, spec.OutFile)
	mustMkdir(filepath.Dir(outAbs))

	var gateLog []string
	var lastErr string
	var code string
	passed := false
	attempt := 0

	for attempt = 1; attempt <= *maxRepair+1; attempt++ {
		// Escalate temperature on repair attempts so regeneration actually
		// differs — at a fixed low temperature the model reproduces the same
		// broken file and the repair loop spins uselessly.
		temp := 0.15 + 0.12*float64(attempt-1)
		if temp > 0.7 {
			temp = 0.7
		}
		fmt.Printf("\n--- Goblin generation attempt %d/%d (temp=%.2f) ---\n", attempt, *maxRepair+1, temp)
		msgs := buildPrompt(spec, contracts, code, lastErr)
		raw, err := callGoblin(*ollama, *model, msgs, temp)
		if err != nil {
			fail("goblin call failed: " + err.Error())
		}
		code = stripFences(raw)
		if err := os.WriteFile(outAbs, []byte(code), 0o644); err != nil {
			fail("write: " + err.Error())
		}
		// Mechanical fix: add missing / drop unused imports deterministically
		// instead of wasting model round-trips on `undefined: fmt`-class errors.
		if normalizeImports(*root, outAbs) {
			if b, err := os.ReadFile(outAbs); err == nil {
				code = string(b)
			}
			fmt.Println("goimports: normalized imports")
		}
		fmt.Printf("wrote %d bytes\n", len(code))

		ok, log := runGates(*root, spec)
		gateLog = log
		for _, l := range log {
			fmt.Println("  " + l)
		}
		if ok {
			passed = true
			fmt.Printf("\n✅ all gates passed on attempt %d\n", attempt)
			break
		}
		lastErr = strings.Join(log, "\n")
		fmt.Printf("✗ gates failed; feeding errors back to the Goblin\n")
	}

	packet := CriticPacket{
		Component:   spec.Name,
		OutFile:     spec.OutFile,
		Accepts:     spec.Accepts,
		Attempts:    attempt,
		GatesPassed: passed,
		GateLog:     gateLog,
		GeneratedBy: *model,
		ReviewFocus: []string{
			"exactly-once / idempotency correctness on any money path",
			"error handling: are downstream failures fail-closed (no silent proceed)?",
			"does it honour the spec's accepted R-* requirements?",
			"concurrency safety of shared handler state",
			"CONTRACT-ASSUMPTION markers present where external facts are unconfirmed",
		},
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
	}
	packetPath := filepath.Join(*root, "factory", "out", sanitize(spec.Name)+".critic-packet.json")
	mustMkdir(filepath.Dir(packetPath))
	b, _ := json.MarshalIndent(packet, "", "  ")
	_ = os.WriteFile(packetPath, b, 0o644)

	fmt.Printf("\n=== Factory result: gatesPassed=%v attempts=%d ===\n", passed, attempt)
	fmt.Printf("critic packet -> %s\n", packetPath)
	if !passed {
		fmt.Println("\n⚠️  Gates never passed — escalate to Claude (Troll) for a rewrite, do not merge.")
		os.Exit(1)
	}
	fmt.Println("\nNext: Claude (Gremlin/Troll) audits the generated file against the review focus above.")
}

// ---- the Goblin (local model) -------------------------------------------------

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type chatReq struct {
	Model       string    `json:"model"`
	Messages    []chatMsg `json:"messages"`
	Stream      bool      `json:"stream"`
	Temperature float64   `json:"temperature"`
	MaxTokens   int       `json:"max_tokens"`
}
type chatResp struct {
	Choices []struct {
		Message chatMsg `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func callGoblin(base, model string, msgs []chatMsg, temp float64) (string, error) {
	body, _ := json.Marshal(chatReq{
		Model: model, Messages: msgs, Stream: false, Temperature: temp, MaxTokens: 2200,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var cr chatResp
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return "", err
	}
	if cr.Error != nil {
		return "", fmt.Errorf("ollama: %s", cr.Error.Message)
	}
	if len(cr.Choices) == 0 {
		return "", fmt.Errorf("ollama: empty response")
	}
	return cr.Choices[0].Message.Content, nil
}

func buildPrompt(spec ComponentSpec, contracts, priorCode, errs string) []chatMsg {
	sys := "You are 'The Goblin', a Go code generator. Output ONLY valid Go source for ONE file. " +
		"No markdown fences, no prose, no explanation. The code MUST compile and pass `go vet`. " +
		"Every package you reference MUST appear in the import block, and every import MUST be used (no unused imports)."

	var b strings.Builder
	fmt.Fprintf(&b, "Generate Go file for component: %s\n", spec.Name)
	fmt.Fprintf(&b, "package %s\n\n", spec.Package)
	fmt.Fprintf(&b, "WHAT IT DOES:\n%s\n\n", spec.Does)
	fmt.Fprintf(&b, "PRECISE INSTRUCTIONS:\n%s\n\n", spec.Guidance)
	fmt.Fprintf(&b, "PRIMARY IMPORTS you will likely need:\n%s\n", strings.Join(spec.AllowedImports, "\n"))
	fmt.Fprintf(&b, "You MAY additionally import any Go STANDARD LIBRARY package you actually use (e.g. fmt, strings, strconv, bytes). Do NOT import any third-party/module package except those listed above.\n\n")
	if len(spec.ForbiddenCalls) > 0 {
		fmt.Fprintf(&b, "FORBIDDEN (must NOT appear — isolation rule): %s\n\n", strings.Join(spec.ForbiddenCalls, " "))
	}
	fmt.Fprintf(&b, "CONTRACT INTERFACES you must code against (do not redefine these types):\n%s\n", contracts)

	if priorCode != "" && errs != "" {
		fmt.Fprintf(&b, "\nYOUR PREVIOUS ATTEMPT FAILED THESE GATES. Produce a COMPLETE corrected file (not a diff). Fix EVERY error below:\n"+
			"- 'undefined: X' where X is a stdlib symbol (fmt, errors, time, ...) → ADD the missing import.\n"+
			"- 'X imported and not used' → REMOVE that import.\n"+
			"- a type/signature mismatch → match the contract interface exactly.\n"+
			"ERRORS:\n%s\n\nPREVIOUS CODE:\n%s\n", errs, priorCode)
	}
	return []chatMsg{{Role: "system", Content: sys}, {Role: "user", Content: b.String()}}
}

var fenceRe = regexp.MustCompile("(?s)```(?:go)?\\n?(.*?)```")

func stripFences(s string) string {
	s = strings.TrimSpace(s)
	if m := fenceRe.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1]) + "\n"
	}
	return s + "\n"
}

// ---- the gates ----------------------------------------------------------------

func runGates(root string, spec ComponentSpec) (bool, []string) {
	var log []string
	ok := true

	// Gate each component on ITS OWN package, not the whole module — so a
	// half-generated sibling component cannot fail this one, and vice versa.
	pkgDir := filepath.Dir(spec.OutFile)
	pkgTarget := "./" + pkgDir + "/..."

	if out, err := runCmd(root, "go", "build", pkgTarget); err != nil {
		ok = false
		log = append(log, "BUILD FAIL:\n"+out)
		return ok, log // no point vetting unbuildable code
	}
	log = append(log, "build: ok")

	if out, err := runCmd(root, "go", "vet", pkgTarget); err != nil {
		ok = false
		log = append(log, "VET FAIL:\n"+out)
	} else {
		log = append(log, "vet: ok")
	}

	// isolation: forbidden imports + forbidden calls in the generated file.
	src, _ := os.ReadFile(filepath.Join(root, spec.OutFile))
	body := string(src)
	for _, fi := range spec.ForbiddenImports {
		if importsContain(body, fi) {
			ok = false
			log = append(log, "ISOLATION FAIL: forbidden import contains "+fi)
		}
	}
	for _, fc := range spec.ForbiddenCalls {
		if strings.Contains(body, fc) {
			ok = false
			log = append(log, "ISOLATION FAIL: forbidden call "+fc+" present (no money on this path)")
		}
	}
	for _, fr := range spec.ForbiddenRefs {
		if strings.Contains(body, fr) {
			ok = false
			log = append(log, "ISOLATION FAIL: forbidden type reference "+fr+" present")
		}
	}
	if ok {
		log = append(log, "isolation: ok")
	}

	// tests, if any exist for the package.
	if hasTests(filepath.Join(root, pkgDir)) {
		if out, err := runCmd(root, "go", "test", "-race", "./"+pkgDir+"/..."); err != nil {
			ok = false
			log = append(log, "TEST FAIL:\n"+out)
		} else {
			log = append(log, "test -race: ok")
		}
	} else {
		log = append(log, "test: (none yet)")
	}
	return ok, log
}

func importsContain(src, needle string) bool {
	start := strings.Index(src, "import")
	if start < 0 {
		return false
	}
	end := strings.Index(src[start:], ")")
	seg := src
	if end > 0 {
		seg = src[start : start+end]
	}
	return strings.Contains(seg, needle)
}

// ---- helpers ------------------------------------------------------------------

// normalizeImports runs goimports -w on the file (mechanical, deterministic).
// Returns true if goimports was found and ran. Fixes missing stdlib imports
// (fmt, strings, ...) and removes unused ones — the bulk of a small model's
// compile errors — without a model round-trip. Silently no-ops if goimports
// is not installed.
func normalizeImports(root, file string) bool {
	bin := goimportsPath(root)
	if bin == "" {
		return false
	}
	_, _ = runCmd(root, bin, "-w", file)
	return true
}

func goimportsPath(root string) string {
	if p, err := exec.LookPath("goimports"); err == nil {
		return p
	}
	if gp, err := runCmd(root, "go", "env", "GOPATH"); err == nil {
		cand := filepath.Join(strings.TrimSpace(gp), "bin", "goimports")
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return ""
}

func runCmd(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func hasTests(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_test.go") {
			return true
		}
	}
	return false
}

func readContracts(root string, files []string) string {
	var b strings.Builder
	for _, f := range files {
		src, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "\n// ===== %s =====\n%s\n", f, string(src))
	}
	return b.String()
}

func loadSpec(p string) ComponentSpec {
	b, err := os.ReadFile(p)
	if err != nil {
		fail("read spec: " + err.Error())
	}
	var s ComponentSpec
	if err := json.Unmarshal(b, &s); err != nil {
		fail("parse spec: " + err.Error())
	}
	return s
}

func mustMkdir(d string) {
	if err := os.MkdirAll(d, 0o755); err != nil {
		fail("mkdir: " + err.Error())
	}
}

var nonword = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func sanitize(s string) string { return strings.Trim(nonword.ReplaceAllString(s, "-"), "-") }

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "factory error: "+msg)
	os.Exit(1)
}
