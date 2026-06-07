package specextract

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ---------------------------------------------------------------------------
// ConfigMaps — provide as JSON: `kubectl get configmap -o json` (single object
// or a List). stdlib-only, so JSON not YAML.
// ---------------------------------------------------------------------------

type k8sConfigMap struct {
	Kind     string            `json:"kind"`
	Metadata struct{ Name string `json:"name"` } `json:"metadata"`
	Data     map[string]string `json:"data"`
	Items    []k8sConfigMap    `json:"items"` // for kind: List
}

// LoadConfigMaps parses one or more ConfigMap JSON files into flat entries.
func LoadConfigMaps(paths []string) ([]ConfigEntry, error) {
	var out []ConfigEntry
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var cm k8sConfigMap
		if err := json.Unmarshal(b, &cm); err != nil {
			return nil, err
		}
		maps := []k8sConfigMap{cm}
		if cm.Kind == "List" || len(cm.Items) > 0 {
			maps = cm.Items
		}
		for _, m := range maps {
			name := m.Metadata.Name
			if name == "" {
				name = filepath.Base(p)
			}
			for k, v := range m.Data {
				out = append(out, ConfigEntry{ConfigMap: name, Key: k, Value: v})
			}
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// DB table details — provide as JSON: a top-level array of Table.
// ---------------------------------------------------------------------------

func LoadTables(path string) ([]Table, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var tables []Table
	if err := json.Unmarshal(b, &tables); err != nil {
		return nil, err
	}
	return tables, nil
}

// ---------------------------------------------------------------------------
// Repo scan — deterministic first pass: enumerate .java files, group by package,
// extract config-read sites and side-effect hints. The heavy structural analysis
// (call graph, dataflow) is delegated to the analyzer ports (see analyze.go).
// ---------------------------------------------------------------------------

var (
	rePackage   = regexp.MustCompile(`^\s*package\s+([\w.]+)\s*;`)
	reValue     = regexp.MustCompile(`@Value\("\$\{([^}:]+)`)
	reCfgProps  = regexp.MustCompile(`@ConfigurationProperties\((?:prefix\s*=\s*)?"([^"]+)"`)
	reGetProp   = regexp.MustCompile(`getProperty\("([^"]+)"`)
	reKafkaSend = regexp.MustCompile(`(kafkaTemplate|producer)\.send\(`)
	reKafkaRecv = regexp.MustCompile(`@KafkaListener`)
	reCache     = regexp.MustCompile(`@Cacheable|@CachePut|@CacheEvict|cache\.(get|put|evict)\(`)
	reRepoSave  = regexp.MustCompile(`\.(save|saveAll|persist|merge|update|insert|delete)\(`)
)

// RepoScan is the deterministic per-repo fact set.
type RepoScan struct {
	Repo      string
	Files     []string                    // all .java files (relative)
	ByModule  map[string][]string         // package -> files
	ReadSites []ConfigReadSite            // config-read sites across the repo
	Hints     map[string][]SideEffect     // package -> deterministic side-effect hints
}

// ScanRepo walks a Java repo and extracts the deterministic facts.
func ScanRepo(repoPath string) (*RepoScan, error) {
	rs := &RepoScan{
		Repo:     filepath.Base(repoPath),
		ByModule: map[string][]string{},
		Hints:    map[string][]SideEffect{},
	}
	err := filepath.Walk(repoPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".java") {
			return nil
		}
		rel, _ := filepath.Rel(repoPath, path)
		rs.Files = append(rs.Files, rel)
		pkg, reads, hints := scanFile(path, rel)
		if pkg == "" {
			pkg = filepath.Dir(rel)
		}
		rs.ByModule[pkg] = append(rs.ByModule[pkg], rel)
		rs.ReadSites = append(rs.ReadSites, reads...)
		rs.Hints[pkg] = append(rs.Hints[pkg], hints...)
		return nil
	})
	return rs, err
}

func scanFile(path, rel string) (pkg string, reads []ConfigReadSite, hints []SideEffect) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, nil
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	seen := map[string]bool{}
	for sc.Scan() {
		line++
		t := sc.Text()
		if pkg == "" {
			if m := rePackage.FindStringSubmatch(t); m != nil {
				pkg = m[1]
			}
		}
		add := func(mech string, ms [][]string) {
			for _, m := range ms {
				reads = append(reads, ConfigReadSite{File: rel, Line: line, Key: m[1], Mechanism: mech, Snippet: strings.TrimSpace(t)})
			}
		}
		add("@Value", reValue.FindAllStringSubmatch(t, -1))
		add("@ConfigurationProperties", reCfgProps.FindAllStringSubmatch(t, -1))
		add("getProperty", reGetProp.FindAllStringSubmatch(t, -1))

		mark := func(re *regexp.Regexp, kind, detail string) {
			if re.MatchString(t) && !seen[kind] {
				seen[kind] = true
				hints = append(hints, SideEffect{Kind: kind, Detail: detail + " (" + rel + ")"})
			}
		}
		mark(reKafkaSend, "kafka-publish", "producer send")
		mark(reKafkaRecv, "kafka-consume", "@KafkaListener")
		mark(reCache, "cache", "spring cache / cache call")
		mark(reRepoSave, "db-write", "repository mutation")
	}
	return pkg, reads, hints
}

// configForModule returns the config entries whose key is referenced by any
// read site in the module (the config->code join that surfaces rules-in-config).
func configForModule(reads []ConfigReadSite, cfg []ConfigEntry) []ConfigEntry {
	refd := map[string]bool{}
	for _, r := range reads {
		refd[r.Key] = true
		// @ConfigurationProperties is a prefix; match by prefix too.
	}
	var out []ConfigEntry
	for _, c := range cfg {
		if refd[c.Key] {
			out = append(out, c)
			continue
		}
		for k := range refd {
			if strings.HasPrefix(c.Key, k+".") {
				out = append(out, c)
				break
			}
		}
	}
	return out
}
