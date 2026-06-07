package specextract

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Pipeline orchestrates the comprehension sweep for one Source:
//
//	ingest (config + DB + repo scan)  -> deterministic facts
//	per-module Synthesize             -> ModuleSpec (LLM meaning, grounded)
//	scanner + heuristics              -> anti-pattern findings
//	assemble                          -> SpecBundle
//
// Phase-2 (characterization capture + shadow/diff) is intentionally NOT here —
// it requires runtime traffic/logs and is the separate equivalence harness.
type Pipeline struct {
	Scanner PatternScanner // deterministic anti-pattern tool (Semgrep/CodeQL); NoopScanner if none
	Synth   Synthesizer    // LLM meaning layer; NoopSynthesizer if none
}

func New(scanner PatternScanner, synth Synthesizer) *Pipeline {
	if scanner == nil {
		scanner = NoopScanner{}
	}
	if synth == nil {
		synth = NoopSynthesizer{}
	}
	return &Pipeline{Scanner: scanner, Synth: synth}
}

func (p *Pipeline) Run(ctx context.Context, src Source) (*SpecBundle, error) {
	cfg, err := LoadConfigMaps(src.ConfigMapPaths)
	if err != nil {
		return nil, err
	}
	tables, err := LoadTables(src.DBSchemaPath)
	if err != nil {
		return nil, err
	}
	scan, err := ScanRepo(src.RepoPath)
	if err != nil {
		return nil, err
	}

	bundle := &SpecBundle{Estate: src.Name, Config: cfg, Tables: tables}

	// readsByFile for per-module attribution.
	readsByFile := map[string][]ConfigReadSite{}
	for _, r := range scan.ReadSites {
		readsByFile[r.File] = append(readsByFile[r.File], r)
	}

	mods := make([]string, 0, len(scan.ByModule))
	for m := range scan.ByModule {
		mods = append(mods, m)
	}
	sort.Strings(mods)

	for _, mod := range mods {
		files := scan.ByModule[mod]
		var reads []ConfigReadSite
		for _, f := range files {
			reads = append(reads, readsByFile[f]...)
		}
		facts := ModuleFacts{
			Repo:       scan.Repo,
			Module:     mod,
			Files:      files,
			ReadSites:  reads,
			ConfigKeys: configForModule(reads, cfg),
			Tables:     tablesForModule(mod, tables),
			Hints:      scan.Hints[mod],
		}
		spec, err := p.Synth.Synthesize(ctx, facts)
		if err != nil {
			return nil, err
		}
		bundle.Modules = append(bundle.Modules, spec)
	}

	// Anti-patterns: deterministic heuristics + optional scanner.
	bundle.AntiPatterns = append(bundle.AntiPatterns, HeuristicAntiPatterns(scan.Repo, scan)...)
	if matches, serr := p.Scanner.Scan(src.RepoPath); serr == nil {
		bundle.AntiPatterns = append(bundle.AntiPatterns, MatchesToFindings(matches)...)
	} else {
		bundle.Note = "scanner skipped: " + serr.Error()
	}

	// DB rule rows are characterization-seed sources — record them as such.
	for _, t := range tables {
		for i, row := range t.RuleRows {
			b, _ := json.Marshal(row)
			bundle.Seeds = append(bundle.Seeds, CharacterizationSeed{
				ModuleRef: "table:" + t.Name,
				Input:     string(b),
				Source:    "data",
				ObservedOutput: "(capture expected output from legacy for row " + itoa(i) + ")",
			})
		}
	}
	return bundle, nil
}

func tablesForModule(mod string, tables []Table) []Table {
	// Heuristic: associate a table if its name token appears in the module path.
	var out []Table
	low := strings.ToLower(mod)
	for _, t := range tables {
		if strings.Contains(low, strings.ToLower(strings.TrimSuffix(t.Name, "s"))) {
			out = append(out, t)
		}
	}
	return out
}

// WriteBundle writes the bundle and a few split artifacts as JSON to outDir.
func WriteBundle(outDir string, b *SpecBundle) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	write := func(name string, v any) error {
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(outDir, name), data, 0o644)
	}
	if err := write("spec-bundle.json", b); err != nil {
		return err
	}
	if err := write("modules.json", b.Modules); err != nil {
		return err
	}
	if err := write("anti-patterns.json", b.AntiPatterns); err != nil {
		return err
	}
	return write("characterization-seeds.json", b.Seeds)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var s []byte
	for i > 0 {
		s = append([]byte{byte('0' + i%10)}, s...)
		i /= 10
	}
	return string(s)
}
