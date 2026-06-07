// Package specextract is the structure for reverse-engineering a Java estate
// (source + k8s ConfigMaps + DB table details) into a typed behavioral spec.
//
// Design: docs/java-migration-factory-design.md. Two layers —
//   - deterministic FACT extraction (this package's ingest/* + analyzer ports), and
//   - LLM MEANING synthesis (Synthesizer), grounded on those facts.
//
// Every Rule traces back to a concrete source (code location / config key / DB
// ref) so nothing is hallucinated. CharacterizationSeeds are the bridge to the
// Phase-2 equivalence harness — capture them here or they are lost.
package specextract

// Source is the input bundle the caller provides for one repo/service.
type Source struct {
	Name           string   `json:"name"`            // logical service/estate name
	RepoPath       string   `json:"repo_path"`       // path to the Java repo
	ConfigMapPaths []string `json:"configmap_paths"` // k8s ConfigMaps as JSON (kubectl get cm -o json)
	DBSchemaPath   string   `json:"db_schema_path"`  // JSON describing tables + rule rows (see Table)
}

// ConfigEntry is one resolved key/value from a k8s ConfigMap.
type ConfigEntry struct {
	ConfigMap string `json:"configmap"`
	Key       string `json:"key"`
	Value     string `json:"value"`
}

// Column / Table describe DB structure AND the rows that drive behavior — for a
// config/DB-rule estate the real spec lives in this data, not only the code.
type Column struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable"`
}

type Table struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Columns     []Column            `json:"columns"`
	RuleRows    []map[string]string `json:"rule_rows,omitempty"` // representative + edge rows that drive branches
}

// ConfigReadSite is a place in the code that reads a config value — the join
// point that turns "rules in config" into traceable rules.
type ConfigReadSite struct {
	File      string `json:"file"`
	Line      int    `json:"line"`
	Key       string `json:"key"`
	Mechanism string `json:"mechanism"` // @Value | @ConfigurationProperties | getProperty
	Snippet   string `json:"snippet"`
}

// RuleSourceKind records WHERE a rule lives so it is always traceable.
type RuleSourceKind string

const (
	SourceCode   RuleSourceKind = "code"
	SourceConfig RuleSourceKind = "config"
	SourceDB     RuleSourceKind = "db"
)

type RuleSource struct {
	Kind RuleSourceKind `json:"kind"`
	Ref  string         `json:"ref"` // file:line | config key | table.column
}

type Rule struct {
	ID          string     `json:"id"`
	Description string     `json:"description"`
	Source      RuleSource `json:"source"`
	DrivingData []string   `json:"driving_data,omitempty"` // config values / DB rows that fire it
	Confidence  float64    `json:"confidence"`
}

type SideEffect struct {
	Kind   string `json:"kind"` // db-write | kafka-publish | cache | downstream
	Detail string `json:"detail"`
}

type OpenQuestion struct {
	Text string `json:"text"`
	Ref  string `json:"ref,omitempty"`
}

// ModuleSpec is the per-module behavioral spec (the Cartographer's unit output).
type ModuleSpec struct {
	Repo          string         `json:"repo"`
	Module        string         `json:"module"` // Java package or dir
	Entrypoints   []string       `json:"entrypoints,omitempty"`
	Rules         []Rule         `json:"rules"`
	SideEffects   []SideEffect   `json:"side_effects,omitempty"`
	Idempotency   string         `json:"idempotency,omitempty"`
	ErrorHandling string         `json:"error_handling,omitempty"`
	Confidence    float64        `json:"confidence"`
	OpenQuestions []OpenQuestion `json:"open_questions,omitempty"`
}

type AntiPatternKind string

const (
	HardcodedConfigRule   AntiPatternKind = "hardcoded-config-rule"
	OverEngineeredService AntiPatternKind = "over-engineered-service"
	CacheMisuse           AntiPatternKind = "cache-misuse"
	KafkaMisuse           AntiPatternKind = "kafka-misuse"
)

type AntiPatternFinding struct {
	Kind            AntiPatternKind `json:"kind"`
	Location        string          `json:"location"`
	Evidence        string          `json:"evidence"`
	Risk            string          `json:"risk"`
	SuggestedTarget string          `json:"suggested_target,omitempty"`
}

// CharacterizationSeed is a concrete input->output example. The bridge to Phase-2
// equivalence testing; unrecoverable later, so capture during comprehension.
type CharacterizationSeed struct {
	ModuleRef      string `json:"module_ref"`
	Input          string `json:"input"`
	ObservedOutput string `json:"observed_output"`
	Source         string `json:"source"` // test | log | data
}

type CrossRepoEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"` // sync-call | kafka-topic | shared-db | shared-lib
}

// SpecBundle is the full extracted artifact for one Source.
type SpecBundle struct {
	Estate       string                 `json:"estate"`
	Modules      []ModuleSpec           `json:"modules"`
	AntiPatterns []AntiPatternFinding   `json:"anti_patterns"`
	Seeds        []CharacterizationSeed `json:"characterization_seeds"`
	Edges        []CrossRepoEdge        `json:"cross_repo_edges"`
	Config       []ConfigEntry          `json:"config"`
	Tables       []Table                `json:"tables"`
	Note         string                 `json:"note,omitempty"`
}

// ModuleFacts is the deterministic input handed to the Synthesizer for one
// module. The LLM turns these facts into a ModuleSpec; it does not invent them.
type ModuleFacts struct {
	Repo       string
	Module     string
	Files      []string
	ReadSites  []ConfigReadSite
	ConfigKeys []ConfigEntry // config entries referenced by this module
	Tables     []Table       // tables this module appears to touch
	Hints      []SideEffect  // deterministic side-effect hints (kafka/cache/db) from the scan
	Snippets   []string      // representative code snippets
}
