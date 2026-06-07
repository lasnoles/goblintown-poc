// Command specextract runs the Phase-1 comprehension sweep on one Java service:
// it ingests the repo + k8s ConfigMaps + DB table details and emits typed spec
// artifacts (ModuleSpec, anti-patterns, characterization seeds).
//
// Usage:
//
//	specextract \
//	  -name billing-svc \
//	  -repo ./repos/billing-svc \
//	  -configmaps cm1.json,cm2.json \   # kubectl get configmap X -o json
//	  -db tables.json \                 # JSON array of {name,columns,rule_rows}
//	  -out ./out/billing-svc \
//	  -synth ollama -ollama http://localhost:11434 -model qwen3-coder:30b
//
// With -synth noop (default) it runs fully offline on the deterministic scan.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/goblinetown/migration-factory/specextract"
)

func main() {
	name := flag.String("name", "service", "logical service/estate name")
	repo := flag.String("repo", "", "path to the Java repo (required)")
	cms := flag.String("configmaps", "", "comma-separated k8s ConfigMap JSON files")
	db := flag.String("db", "", "JSON file describing DB tables + rule rows")
	out := flag.String("out", "./out", "output directory for artifacts")
	synth := flag.String("synth", "noop", "synthesizer: noop | ollama")
	scanner := flag.String("scanner", "noop", "pattern scanner: noop | semgrep")
	semgrepCfg := flag.String("semgrep-config", "p/java", "semgrep ruleset (path or registry ref)")
	ollama := flag.String("ollama", "http://localhost:11434", "OpenAI-compatible base URL")
	model := flag.String("model", "qwen3-coder:30b", "model for ollama synth")
	flag.Parse()

	if *repo == "" {
		fmt.Fprintln(os.Stderr, "error: -repo is required")
		flag.Usage()
		os.Exit(2)
	}

	src := specextract.Source{
		Name:         *name,
		RepoPath:     *repo,
		DBSchemaPath: *db,
	}
	if *cms != "" {
		src.ConfigMapPaths = strings.Split(*cms, ",")
	}

	var sc specextract.PatternScanner = specextract.NoopScanner{}
	if *scanner == "semgrep" {
		sc = specextract.SemgrepScanner{Config: *semgrepCfg}
	}

	var sy specextract.Synthesizer = specextract.NoopSynthesizer{}
	if *synth == "ollama" {
		sy = specextract.OllamaSynthesizer{BaseURL: *ollama, Model: *model}
	}

	p := specextract.New(sc, sy)
	bundle, err := p.Run(context.Background(), src)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if err := specextract.WriteBundle(*out, bundle); err != nil {
		fmt.Fprintln(os.Stderr, "write error:", err)
		os.Exit(1)
	}

	fmt.Printf("=== specextract: %s ===\n", *name)
	fmt.Printf("modules:               %d\n", len(bundle.Modules))
	fmt.Printf("config entries:        %d\n", len(bundle.Config))
	fmt.Printf("tables:                %d\n", len(bundle.Tables))
	fmt.Printf("anti-pattern findings: %d\n", len(bundle.AntiPatterns))
	fmt.Printf("characterization seeds:%d\n", len(bundle.Seeds))
	if bundle.Note != "" {
		fmt.Printf("note: %s\n", bundle.Note)
	}
	fmt.Printf("artifacts -> %s/\n", *out)
}
