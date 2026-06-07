package specextract

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

// PatternScanner is the port for a deterministic multi-repo pattern tool.
// Implementations: Semgrep (provided), or wrap CodeQL / jQAssistant the same way.
type PatternScanner interface {
	Scan(repoPath string) ([]PatternMatch, error)
	Name() string
}

type PatternMatch struct {
	RuleID  string
	File    string
	Line    int
	Message string
}

// NoopScanner is the default — no external tool required.
type NoopScanner struct{}

func (NoopScanner) Name() string                              { return "noop" }
func (NoopScanner) Scan(string) ([]PatternMatch, error)       { return nil, nil }

// SemgrepScanner shells out to `semgrep --json`. Config is a ruleset path or a
// registry ref (e.g. "p/java"). Returns a clear note (not an error) if semgrep
// is not installed, so the pipeline still runs on the deterministic scan alone.
type SemgrepScanner struct {
	Config string // e.g. "p/java" or "./semgrep-rules/"
	Bin    string // default "semgrep"
}

func (s SemgrepScanner) Name() string { return "semgrep" }

func (s SemgrepScanner) Scan(repoPath string) ([]PatternMatch, error) {
	bin := s.Bin
	if bin == "" {
		bin = "semgrep"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("semgrep not installed (skip): %w", err)
	}
	cfg := s.Config
	if cfg == "" {
		cfg = "p/java"
	}
	out, err := exec.Command(bin, "--json", "--quiet", "--config", cfg, repoPath).Output()
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Results []struct {
			CheckID string `json:"check_id"`
			Path    string `json:"path"`
			Start   struct{ Line int `json:"line"` } `json:"start"`
			Extra   struct{ Message string `json:"message"` } `json:"extra"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, err
	}
	var ms []PatternMatch
	for _, r := range parsed.Results {
		ms = append(ms, PatternMatch{RuleID: r.CheckID, File: r.Path, Line: r.Start.Line, Message: r.Extra.Message})
	}
	return ms, nil
}

// HeuristicAntiPatterns flags CANDIDATES from the deterministic scan alone, so
// the pipeline is useful even without Semgrep or an LLM. Everything is risk
// "needs-review" — a candidate to confirm, never a verdict.
func HeuristicAntiPatterns(repo string, scan *RepoScan) []AntiPatternFinding {
	var out []AntiPatternFinding
	// Count config-read sites per module.
	readsByModule := map[string]int{}
	for _, r := range scan.ReadSites {
		// attribute by file's module via ByModule reverse lookup
		for pkg, files := range scan.ByModule {
			for _, f := range files {
				if f == r.File {
					readsByModule[pkg]++
				}
			}
		}
	}
	for pkg, hints := range scan.Hints {
		has := func(kind string) bool {
			for _, h := range hints {
				if h.Kind == kind {
					return true
				}
			}
			return false
		}
		loc := repo + ":" + pkg
		if has("kafka-publish") && has("db-write") {
			out = append(out, AntiPatternFinding{
				Kind: KafkaMisuse, Location: loc,
				Evidence: "DB write and Kafka publish in the same module",
				Risk:     "needs-review: possible dual-write (no transactional outbox)",
				SuggestedTarget: "transactional outbox + relay",
			})
		}
		if has("cache") && has("db-write") {
			out = append(out, AntiPatternFinding{
				Kind: CacheMisuse, Location: loc,
				Evidence: "cache usage alongside DB mutation in the same module",
				Risk:     "needs-review: verify cache invalidation / not caching mutable state",
			})
		}
		if readsByModule[pkg] >= 5 {
			out = append(out, AntiPatternFinding{
				Kind: HardcodedConfigRule, Location: loc,
				Evidence: fmt.Sprintf("%d config-read sites — behavior likely driven by config/DB", readsByModule[pkg]),
				Risk:     "needs-review: rules in config/DB hide the spec; capture driving data as characterization seeds",
			})
		}
	}
	return out
}

// MatchesToFindings converts scanner output into findings (best-effort mapping).
func MatchesToFindings(ms []PatternMatch) []AntiPatternFinding {
	var out []AntiPatternFinding
	for _, m := range ms {
		kind := KafkaMisuse
		id := strings.ToLower(m.RuleID)
		switch {
		case strings.Contains(id, "cache"):
			kind = CacheMisuse
		case strings.Contains(id, "config") || strings.Contains(id, "value"):
			kind = HardcodedConfigRule
		case strings.Contains(id, "kafka") || strings.Contains(id, "producer"):
			kind = KafkaMisuse
		default:
			kind = OverEngineeredService
		}
		out = append(out, AntiPatternFinding{
			Kind: kind, Location: fmt.Sprintf("%s:%d", m.File, m.Line),
			Evidence: m.RuleID, Risk: m.Message,
		})
	}
	return out
}
