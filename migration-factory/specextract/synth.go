package specextract

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Synthesizer turns deterministic ModuleFacts into a ModuleSpec — the LLM
// "meaning" layer. It must ground its output in the facts (it receives the
// read sites, config, tables, hints) and never invent rules.
type Synthesizer interface {
	Synthesize(ctx context.Context, f ModuleFacts) (ModuleSpec, error)
}

// NoopSynthesizer builds a deterministic skeleton spec from the facts alone — no
// model required. Useful to run the pipeline end-to-end and to seed human review.
type NoopSynthesizer struct{}

func (NoopSynthesizer) Synthesize(_ context.Context, f ModuleFacts) (ModuleSpec, error) {
	spec := ModuleSpec{Repo: f.Repo, Module: f.Module, Confidence: 0.2}
	for i, rs := range f.ReadSites {
		spec.Rules = append(spec.Rules, Rule{
			ID:          fmt.Sprintf("%s-cfg-%d", f.Module, i),
			Description: fmt.Sprintf("Behavior gated by config key %q (mechanism %s) — confirm semantics", rs.Key, rs.Mechanism),
			Source:      RuleSource{Kind: SourceConfig, Ref: rs.Key},
			Confidence:  0.2,
		})
	}
	for _, t := range f.Tables {
		spec.Rules = append(spec.Rules, Rule{
			ID:          fmt.Sprintf("%s-db-%s", f.Module, t.Name),
			Description: fmt.Sprintf("Behavior driven by table %q — capture rule rows as characterization seeds", t.Name),
			Source:      RuleSource{Kind: SourceDB, Ref: t.Name},
			Confidence:  0.2,
		})
	}
	spec.SideEffects = f.Hints
	spec.OpenQuestions = []OpenQuestion{{Text: "LLM synthesis not run — rules are deterministic placeholders pending semantic extraction."}}
	return spec, nil
}

// OllamaSynthesizer calls a local OpenAI-compatible model (the Goblin) to turn
// facts into a structured ModuleSpec. Point BaseURL at any OpenAI-compatible
// endpoint (Ollama, LM Studio) and Model at the served model.
type OllamaSynthesizer struct {
	BaseURL string // e.g. http://localhost:11434
	Model   string // e.g. qwen3-coder:30b
}

type chatMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (o OllamaSynthesizer) Synthesize(ctx context.Context, f ModuleFacts) (ModuleSpec, error) {
	prompt := buildSynthPrompt(f)
	body, _ := json.Marshal(map[string]any{
		"model":       o.Model,
		"stream":      false,
		"temperature": 0.1,
		"max_tokens":  1800,
		"messages": []chatMsg{
			{Role: "system", Content: "You extract a behavioral spec from FACTS about a Java module. Output ONLY a JSON object matching the ModuleSpec schema. Ground every rule in a provided fact (a config key, table, or file). Do not invent rules. Mark uncertainty as open_questions with low confidence."},
			{Role: "user", Content: prompt},
		},
	})
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, http.MethodPost, strings.TrimRight(o.BaseURL, "/")+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ModuleSpec{}, err
	}
	defer resp.Body.Close()
	var cr struct {
		Choices []struct{ Message chatMsg `json:"message"` } `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
		return ModuleSpec{}, err
	}
	if len(cr.Choices) == 0 {
		return ModuleSpec{}, fmt.Errorf("empty model response")
	}
	spec, err := parseModuleSpec(cr.Choices[0].Message.Content)
	if err != nil {
		// Fall back to the deterministic skeleton rather than failing the run.
		ns, _ := NoopSynthesizer{}.Synthesize(ctx, f)
		ns.OpenQuestions = append(ns.OpenQuestions, OpenQuestion{Text: "LLM output was not valid ModuleSpec JSON: " + err.Error()})
		return ns, nil
	}
	spec.Repo, spec.Module = f.Repo, f.Module
	return spec, nil
}

func buildSynthPrompt(f ModuleFacts) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Module: %s (repo %s)\n\nFILES:\n", f.Module, f.Repo)
	for _, fl := range f.Files {
		fmt.Fprintf(&b, "- %s\n", fl)
	}
	fmt.Fprintf(&b, "\nCONFIG-READ SITES (key <- mechanism @ file:line):\n")
	for _, r := range f.ReadSites {
		fmt.Fprintf(&b, "- %s <- %s @ %s:%d\n", r.Key, r.Mechanism, r.File, r.Line)
	}
	fmt.Fprintf(&b, "\nRESOLVED CONFIG VALUES (the data that drives the rules):\n")
	for _, c := range f.ConfigKeys {
		fmt.Fprintf(&b, "- %s = %s  [%s]\n", c.Key, c.Value, c.ConfigMap)
	}
	fmt.Fprintf(&b, "\nTABLES TOUCHED:\n")
	for _, t := range f.Tables {
		fmt.Fprintf(&b, "- %s (%d rule rows)\n", t.Name, len(t.RuleRows))
	}
	fmt.Fprintf(&b, "\nSIDE-EFFECT HINTS:\n")
	for _, h := range f.Hints {
		fmt.Fprintf(&b, "- %s: %s\n", h.Kind, h.Detail)
	}
	b.WriteString(`
Produce JSON: {"entrypoints":[],"rules":[{"id","description","source":{"kind":"code|config|db","ref"},"driving_data":[],"confidence":0..1}],"side_effects":[{"kind","detail"}],"idempotency","error_handling","confidence":0..1,"open_questions":[{"text","ref"}]}`)
	return b.String()
}

func parseModuleSpec(s string) (ModuleSpec, error) {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "```"); i >= 0 {
		s = s[i+3:]
		if strings.HasPrefix(s, "json") {
			s = s[4:]
		}
		if j := strings.Index(s, "```"); j >= 0 {
			s = s[:j]
		}
	}
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return ModuleSpec{}, fmt.Errorf("no JSON object found")
	}
	var spec ModuleSpec
	if err := json.Unmarshal([]byte(s[start:end+1]), &spec); err != nil {
		return ModuleSpec{}, err
	}
	return spec, nil
}
