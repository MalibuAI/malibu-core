package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	registryDir          = "catalog/models"
	orphansFileName      = "rate-card-orphans.toml"
	maxRegistryFileBytes = 64 << 10
	maxRegistryFiles     = 2048

	trustTierTEE          = "tee"
	trustTierRouted       = "routed"
	trustTierAppleSilicon = "apple_silicon"

	statusActive     = "active"
	statusDeprecated = "deprecated"

	defaultMaxPromptTokens = 40
	maxPromptTokensCeiling = 512
	maxContextWindow       = 16 << 20
	minCreatedUnix         = 1_500_000_000 // 2017-07-14
	maxCreatedUnix         = 4_102_444_800 // 2100-01-01
)

// Capabilities is the verified capability block of one canonical model.
type Capabilities struct {
	Vision                    bool              `toml:"vision" json:"vision"`
	Tools                     bool              `toml:"tools" json:"tools"`
	CustomTools               bool              `toml:"custom_tools" json:"custom_tools"`
	Reasoning                 bool              `toml:"reasoning" json:"reasoning"`
	SupportedReasoningEfforts []string          `toml:"supported_reasoning_efforts" json:"supported_reasoning_efforts"`
	ReasoningEffortMap        map[string]string `toml:"reasoning_effort_map" json:"reasoning_effort_map"`
	ReasoningField            string            `toml:"reasoning_field" json:"reasoning_field"`
	ResponseFormat            bool              `toml:"response_format" json:"response_format"`
}

// ProbeOverrides holds reviewed per-model exceptions to live probe defaults.
type ProbeOverrides struct {
	MaxPromptTokens int    `toml:"max_prompt_tokens"`
	Reason          string `toml:"reason"`
}

// Serving is the upstream-declared serving precision of a routed or TEE model.
// It is not probe-verified, so ClaimsSHA256 does not cover it.
type Serving struct {
	// Quantization is a format, "unknown", or "mixed" when serving legs disagree.
	Quantization string `toml:"quantization"`
	// Quantizations lists the distinct upstream values; required exactly when mixed.
	Quantizations []string `toml:"quantizations"`
	// BaseCheckpoint is a Hugging Face repo id or vendor release id.
	BaseCheckpoint string `toml:"base_checkpoint"`
	// PrecisionSource says where a concrete quantization comes from.
	PrecisionSource string `toml:"precision_source"`
}

// Verification records the most recent successful live probe run.
type Verification struct {
	VerifiedAt    string `toml:"verified_at"`
	ProbeEvidence string `toml:"probe_evidence"`
	ClaimsSHA256  string `toml:"claims_sha256"`
}

// Model is one canonical registry entry (catalog/models/<org>/<model>.toml).
type Model struct {
	ID              string          `toml:"id"`
	PublicID        string          `toml:"public_id"`
	DisplayName     string          `toml:"display_name"`
	OwnedBy         string          `toml:"owned_by"`
	Created         int64           `toml:"created"`
	Aliases         []string        `toml:"aliases"`
	ContextWindow   int             `toml:"context_window"`
	MaxOutputTokens int64           `toml:"max_output_tokens"`
	TrustTier       string          `toml:"trust_tier"`
	Uncensored      bool            `toml:"uncensored"`
	Status          string          `toml:"status"`
	Capabilities    Capabilities    `toml:"capabilities"`
	Probe           *ProbeOverrides `toml:"probe"`
	Serving         *Serving        `toml:"serving"`
	Verification    *Verification   `toml:"verification"`

	// RelPath is the slash-separated path relative to catalog/models.
	RelPath string `toml:"-"`
}

// Routed reports whether the model is served by the gateway router backend.
func (m Model) Routed() bool {
	return m.TrustTier == trustTierRouted || m.TrustTier == trustTierTEE
}

// MaxPromptTokens is the hidden prompt-token bloat ceiling for the 10-token probe.
func (m Model) MaxPromptTokens() int {
	if m.Probe != nil && m.Probe.MaxPromptTokens > 0 {
		return m.Probe.MaxPromptTokens
	}
	return defaultMaxPromptTokens
}

// Orphan is a rate-card row that intentionally maps to no registry model.
type Orphan struct {
	ID       string `toml:"id"`
	PublicID string `toml:"public_id"`
	Reason   string `toml:"reason"`
}

type orphanFile struct {
	Orphans []Orphan `toml:"orphan"`
}

// Registry is the fully loaded catalog/models tree.
type Registry struct {
	Models  []Model
	Orphans []Orphan
	// PublicIDLock is the append-only public ID -> catalog key lock (#117).
	PublicIDLock map[string]string
}

var requiredModelKeys = [][]string{
	{"id"}, {"public_id"}, {"display_name"}, {"owned_by"}, {"created"}, {"aliases"},
	{"context_window"}, {"max_output_tokens"}, {"trust_tier"}, {"uncensored"}, {"status"},
	{"capabilities", "vision"}, {"capabilities", "tools"}, {"capabilities", "custom_tools"},
	{"capabilities", "reasoning"}, {"capabilities", "supported_reasoning_efforts"},
	{"capabilities", "reasoning_effort_map"}, {"capabilities", "reasoning_field"},
	{"capabilities", "response_format"},
}

var (
	pathSegmentRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	ownedByRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	evidenceURLRe  = regexp.MustCompile(`^https://github\.com/MalibuAI/malibu-core/actions/runs/[0-9]{1,20}(/attempts/[0-9]{1,4})?$`)
	ipv4Re         = regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`)
	secretKeyRe    = regexp.MustCompile(`\b(?:sk|mp|mps|ghp|gho|xox[abp])[-_][A-Za-z0-9_-]{8,}`)
	forbiddenTerms = []string{"://", "api_key", "apikey", "secret", "token=", "bearer ", "/users/", "/home/", "/opt/", "/var/", ".internal", ".local", "localhost", "tailscale", ".ts.net", "ssh "}
)

// LoadRegistry reads and strictly decodes every TOML file under root/catalog/models.
func LoadRegistry(root string) (*Registry, []error) {
	dir := filepath.Join(root, filepath.FromSlash(registryDir))
	reg := &Registry{}
	var errs []error
	count := 0
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			errs = append(errs, fmt.Errorf("%s: symlinks are not allowed in %s", rel, registryDir))
			return nil
		}
		depth := strings.Count(rel, "/") + 1
		if d.IsDir() {
			if depth != 1 || !pathSegmentRe.MatchString(d.Name()) {
				errs = append(errs, fmt.Errorf("%s: unexpected directory (layout is %s/<org>/<model>.toml)", rel, registryDir))
				return fs.SkipDir
			}
			return nil
		}
		if d.Name() == ".DS_Store" {
			return nil // untracked Finder metadata on macOS checkouts
		}
		if !d.Type().IsRegular() {
			errs = append(errs, fmt.Errorf("%s: not a regular file", rel))
			return nil
		}
		count++
		if count > maxRegistryFiles {
			return fmt.Errorf("more than %d files under %s", maxRegistryFiles, registryDir)
		}
		switch {
		case depth == 1 && rel == "README.md":
			return nil
		case depth == 1 && rel == orphansFileName:
			orphans, oErr := loadOrphans(p)
			if oErr != nil {
				errs = append(errs, fmt.Errorf("%s: %w", rel, oErr))
				return nil
			}
			reg.Orphans = orphans
			return nil
		case depth == 2 && strings.HasSuffix(rel, ".toml"):
			m, mErrs := loadModel(p, rel)
			errs = append(errs, mErrs...)
			if m != nil {
				reg.Models = append(reg.Models, *m)
			}
			return nil
		default:
			errs = append(errs, fmt.Errorf("%s: unexpected file (layout is %s/<org>/<model>.toml)", rel, registryDir))
			return nil
		}
	})
	if walkErr != nil {
		errs = append(errs, fmt.Errorf("walk %s: %w", registryDir, walkErr))
	}
	sort.Slice(reg.Models, func(i, j int) bool { return reg.Models[i].ID < reg.Models[j].ID })
	lock, err := loadPublicIDLock(root)
	if err != nil {
		errs = append(errs, err)
		lock = map[string]string{}
	}
	reg.PublicIDLock = lock
	return reg, errs
}

func readBounded(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRegistryFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRegistryFileBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxRegistryFileBytes)
	}
	return raw, nil
}

func loadModel(p, rel string) (*Model, []error) {
	raw, err := readBounded(p)
	if err != nil {
		return nil, []error{fmt.Errorf("%s: %w", rel, err)}
	}
	var m Model
	md, err := toml.Decode(string(raw), &m)
	if err != nil {
		return nil, []error{fmt.Errorf("%s: toml decode: %w", rel, err)}
	}
	var errs []error
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		sort.Strings(keys)
		errs = append(errs, fmt.Errorf("%s: unknown keys %s", rel, strings.Join(keys, ", ")))
	}
	for _, key := range requiredModelKeys {
		if !md.IsDefined(key...) {
			errs = append(errs, fmt.Errorf("%s: required key %q is missing", rel, strings.Join(key, ".")))
		}
	}
	if md.IsDefined("serving") && !md.IsDefined("serving", "quantization") {
		errs = append(errs, fmt.Errorf("%s: [serving] requires quantization (use \"unknown\" when not declared)", rel))
	}
	if md.IsDefined("verification") {
		if !md.IsDefined("verification", "verified_at") || !md.IsDefined("verification", "probe_evidence") || !md.IsDefined("verification", "claims_sha256") {
			errs = append(errs, fmt.Errorf("%s: [verification] requires verified_at, probe_evidence, and claims_sha256", rel))
		}
	}
	m.RelPath = rel
	return &m, errs
}

func loadOrphans(p string) ([]Orphan, error) {
	raw, err := readBounded(p)
	if err != nil {
		return nil, err
	}
	var of orphanFile
	md, err := toml.Decode(string(raw), &of)
	if err != nil {
		return nil, fmt.Errorf("toml decode: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown keys %v", undecoded)
	}
	return of.Orphans, nil
}

// expectedRelPath is the only allowed file location for a canonical ID.
func expectedRelPath(m Model) string {
	if strings.Contains(m.ID, "/") {
		return m.ID + ".toml"
	}
	return m.OwnedBy + "/" + m.ID + ".toml"
}

// ValidateRegistry runs schema, uniqueness, alias, cross-field, public-safety,
// and canonical gateway validation over the loaded registry.
func ValidateRegistry(reg *Registry, now time.Time) []error {
	var errs []error
	add := func(m Model, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", m.RelPath, fmt.Sprintf(format, args...)))
	}
	if len(reg.Models) == 0 {
		return []error{fmt.Errorf("%s contains no models", registryDir)}
	}
	for _, m := range reg.Models {
		validateModelFields(m, now, add)
	}
	errs = append(errs, validateUniqueness(reg.Models)...)

	// Canonical owner of route metadata invariants (efforts, effort maps,
	// reasoning_field, alias/ID normalization collisions) is the gateway config
	// validator; feed it the same payload the router snapshot generator emits.
	cfgModels := make([]config.RouterBackendModelConfig, 0, len(reg.Models))
	for _, m := range reg.Models {
		c := toRouteConfig(m)
		c.UpstreamID = m.ID
		cfgModels = append(cfgModels, c)
	}
	if err := config.ValidateRouterBackendModels(config.RouterBackendConfig{}, cfgModels); err != nil {
		errs = append(errs, fmt.Errorf("gateway route validation: %w", err))
	}
	return errs
}

func validateModelFields(m Model, now time.Time, add func(Model, string, ...any)) {
	if strings.TrimSpace(m.ID) != m.ID || m.ID == "" {
		add(m, "id must be non-empty without surrounding whitespace")
	}
	if parts := strings.Split(m.ID, "/"); len(parts) > 2 {
		add(m, "id %q must be <org>/<model> or <model>", m.ID)
	} else {
		for _, seg := range parts {
			if !pathSegmentRe.MatchString(seg) {
				add(m, "id segment %q must match %s", seg, pathSegmentRe.String())
			}
		}
	}
	if want := expectedRelPath(m); m.RelPath != want {
		add(m, "file must live at %s/%s for id %q", registryDir, want, m.ID)
	}
	if strings.TrimSpace(m.DisplayName) != m.DisplayName || m.DisplayName == "" || len(m.DisplayName) > 80 {
		add(m, "display_name must be 1..80 characters without surrounding whitespace")
	}
	if !ownedByRe.MatchString(m.OwnedBy) {
		add(m, "owned_by %q must match %s", m.OwnedBy, ownedByRe.String())
	}
	if m.Created < minCreatedUnix || m.Created > maxCreatedUnix {
		add(m, "created %d must be a Unix timestamp in seconds between %d and %d", m.Created, minCreatedUnix, maxCreatedUnix)
	}
	if m.ContextWindow <= 0 || m.ContextWindow > maxContextWindow {
		add(m, "context_window must be in 1..%d", maxContextWindow)
	}
	if m.MaxOutputTokens <= 0 || m.MaxOutputTokens > config.ModelMaxOutputTokensCeiling {
		add(m, "max_output_tokens must be in 1..%d", config.ModelMaxOutputTokensCeiling)
	}
	if m.ContextWindow > 0 && m.MaxOutputTokens > int64(m.ContextWindow) {
		add(m, "max_output_tokens %d exceeds context_window %d", m.MaxOutputTokens, m.ContextWindow)
	}
	switch m.TrustTier {
	case trustTierTEE, trustTierRouted, trustTierAppleSilicon:
	default:
		add(m, "trust_tier %q must be one of tee, routed, apple_silicon", m.TrustTier)
	}
	switch m.Status {
	case statusActive, statusDeprecated:
	default:
		add(m, "status %q must be active or deprecated", m.Status)
	}
	seenAlias := map[string]struct{}{}
	for i, a := range m.Aliases {
		if strings.TrimSpace(a) != a || a == "" {
			add(m, "aliases[%d] must be non-empty without surrounding whitespace", i)
		}
		if parts := strings.Split(a, "/"); len(parts) > 2 {
			add(m, "aliases[%d] %q must be <org>/<model> or <model>", i, a)
		} else {
			for _, seg := range parts {
				if !pathSegmentRe.MatchString(seg) {
					add(m, "aliases[%d] segment %q must match %s (ASCII only)", i, seg, pathSegmentRe.String())
				}
			}
		}
		if _, dup := seenAlias[strings.ToLower(a)]; dup {
			add(m, "aliases[%d] %q is listed twice", i, a)
		}
		seenAlias[strings.ToLower(a)] = struct{}{}
		if strings.EqualFold(a, m.ID) {
			add(m, "aliases[%d] %q repeats the canonical id", i, a)
		}
	}
	if !sort.StringsAreSorted(m.Aliases) {
		add(m, "aliases must be sorted for deterministic review diffs")
	}

	c := m.Capabilities
	if c.Reasoning {
		if len(c.SupportedReasoningEfforts) == 0 {
			add(m, "capabilities.reasoning=true requires non-empty supported_reasoning_efforts")
		}
		if c.ReasoningField == "" {
			add(m, "capabilities.reasoning=true requires reasoning_field")
		}
	} else {
		if len(c.SupportedReasoningEfforts) > 0 || len(c.ReasoningEffortMap) > 0 || c.ReasoningField != "" {
			add(m, "capabilities.reasoning=false forbids supported_reasoning_efforts, reasoning_effort_map, and reasoning_field")
		}
	}
	if c.ReasoningField != "" && !config.ValidReasoningFieldValue(c.ReasoningField) {
		add(m, "capabilities.reasoning_field %q is not a gateway reasoning field", c.ReasoningField)
	}
	seenEffort := map[string]struct{}{}
	for _, e := range c.SupportedReasoningEfforts {
		if e != strings.ToLower(strings.TrimSpace(e)) || !config.ValidReasoningEffortValue(e) {
			add(m, "supported_reasoning_efforts value %q must be one of %v (lowercase)", e, config.CanonicalReasoningEffortOrder)
		}
		if _, dup := seenEffort[e]; dup {
			add(m, "supported_reasoning_efforts repeats %q", e)
		}
		seenEffort[e] = struct{}{}
	}
	lastRank := -1
	for _, e := range c.SupportedReasoningEfforts {
		for rank, level := range config.CanonicalReasoningEffortOrder {
			if level == e {
				if rank <= lastRank {
					add(m, "supported_reasoning_efforts must follow canonical order %v", config.CanonicalReasoningEffortOrder)
				}
				lastRank = rank
			}
		}
	}
	for k, v := range c.ReasoningEffortMap {
		if _, ok := seenEffort[v]; !ok {
			add(m, "reasoning_effort_map %q -> %q must target a supported_reasoning_efforts value", k, v)
		}
		if _, ok := seenEffort[k]; ok {
			add(m, "reasoning_effort_map key %q is already a supported effort; remove the mapping", k)
		}
	}
	if c.CustomTools && !c.Tools {
		add(m, "capabilities.custom_tools=true requires tools=true")
	}

	if m.Probe != nil {
		if m.Probe.MaxPromptTokens <= defaultMaxPromptTokens || m.Probe.MaxPromptTokens > maxPromptTokensCeiling {
			add(m, "probe.max_prompt_tokens must be in %d..%d (omit [probe] to use the default %d)", defaultMaxPromptTokens+1, maxPromptTokensCeiling, defaultMaxPromptTokens)
		}
		if len(strings.TrimSpace(m.Probe.Reason)) < 10 {
			add(m, "probe.reason must explain the reviewed prompt-token overhead")
		}
	}
	if m.Serving != nil {
		validateServing(m, add)
	}
	if v := m.Verification; v != nil {
		if t, err := time.Parse(time.RFC3339, v.VerifiedAt); err != nil || !strings.HasSuffix(v.VerifiedAt, "Z") || t.After(now.Add(time.Hour)) {
			add(m, "verification.verified_at must be a UTC RFC 3339 string (not in the future) such as \"2026-12-10T00:00:00Z\"")
		}
		if !evidenceURLRe.MatchString(v.ProbeEvidence) {
			add(m, "verification.probe_evidence must be a MalibuAI/malibu-core GitHub Actions run URL")
		}
		if !claimsSHA256Re.MatchString(v.ClaimsSHA256) {
			add(m, "verification.claims_sha256 must be a lowercase hex SHA-256")
		} else if got := ClaimsSHA256(m); got != v.ClaimsSHA256 {
			add(m, "claims changed since verification (claims_sha256 %s != %s); re-run live probes and re-stamp, or remove [verification]", v.ClaimsSHA256[:12], got[:12])
		}
	}

	// Public-safety lint: the registry is published; reject anything that looks
	// like infrastructure detail. Routing topology and credentials stay host-side.
	fields := append([]string{m.ID, m.DisplayName, m.OwnedBy}, m.Aliases...)
	if m.Probe != nil {
		fields = append(fields, m.Probe.Reason)
	}
	if m.Serving != nil {
		fields = append(fields, m.Serving.BaseCheckpoint)
	}
	for _, problem := range publicSafetyProblems(fields...) {
		add(m, "%s", problem)
	}
}

// Serving quantization formats.
var servingQuantizations = map[string]bool{
	"bf16": true, "fp16": true, "fp8": true, "fp4": true, "mxfp4": true,
	"int8": true, "int4": true, "gguf": true,
}

var baseCheckpointRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(?:[/:@][A-Za-z0-9][A-Za-z0-9._+-]*){0,3}$`)

var (
	allDigitsDotsRe = regexp.MustCompile(`^[0-9.]+$`)
	portRe          = regexp.MustCompile(`:[0-9]+(?:$|[/@])`)
	schemeLike      = map[string]bool{"http": true, "https": true, "ftp": true, "ws": true, "wss": true, "file": true, "data": true, "javascript": true, "vbscript": true, "blob": true, "about": true, "mailto": true}
)

// validBaseCheckpoint accepts a Hugging Face repo id (org/name, optional @revision)
// or a vendor release id (vendor:release). Host names, IPs, host:port and URL-like
// values are rejected even before the public-safety lint.
func validBaseCheckpoint(v string) bool {
	if len(v) > 160 || !baseCheckpointRe.MatchString(v) || strings.Contains(v, "..") {
		return false
	}
	if allDigitsDotsRe.MatchString(v) || portRe.MatchString(v) {
		return false
	}
	head := strings.ToLower(strings.FieldsFunc(v, func(r rune) bool { return r == '/' || r == ':' || r == '@' })[0])
	if schemeLike[head] {
		return false
	}
	// The first segment is an org or vendor name: a dot makes it look like a host.
	if j := strings.IndexAny(v, ":@/"); j >= 0 && strings.Contains(v[:j], ".") {
		return false
	}
	// '@revision' only after org/name.
	if i := strings.Index(v, "@"); i >= 0 && !strings.Contains(v[:i], "/") {
		return false
	}
	// A bare machine name (gpubox/model, localhost/model) is structurally an org:
	// only public model vendors are accepted.
	return baseCheckpointOrgs[head]
}

// baseCheckpointOrgs are the public model vendors (Hugging Face orgs or vendor
// ids, lowercase) a base_checkpoint may name. Add a vendor here in the same
// change that first uses it.
var baseCheckpointOrgs = map[string]bool{
	"anthropic": true, "deepseek-ai": true, "google": true, "inclusionai": true,
	"meta-llama": true, "minimaxai": true, "mistralai": true, "moonshotai": true,
	"nvidia": true, "openai": true, "qwen": true, "tencent": true,
	"thinkingmachines": true, "xai-org": true, "xiaomimimo": true, "zai-org": true,
}

func validateServing(m Model, add func(Model, string, ...any)) {
	s := m.Serving
	if m.TrustTier != trustTierRouted && m.TrustTier != trustTierTEE {
		add(m, "[serving] is only for routed and tee models (trust_tier %q)", m.TrustTier)
	}
	q := s.Quantization
	concrete := servingQuantizations[q]
	if !concrete && q != "unknown" && q != "mixed" {
		add(m, "serving.quantization %q must be one of bf16, fp16, fp8, fp4, mxfp4, int8, int4, gguf, unknown, mixed", q)
	}
	if q == "mixed" {
		if len(s.Quantizations) < 2 {
			add(m, "serving.quantization=\"mixed\" requires at least two serving.quantizations")
		}
		seen := map[string]bool{}
		for _, v := range s.Quantizations {
			if !servingQuantizations[v] && v != "unknown" {
				add(m, "serving.quantizations value %q is not a quantization", v)
			}
			if seen[v] {
				add(m, "serving.quantizations repeats %q", v)
			}
			seen[v] = true
		}
		if !sort.StringsAreSorted(s.Quantizations) {
			add(m, "serving.quantizations must be sorted")
		}
	} else if len(s.Quantizations) > 0 {
		add(m, "serving.quantizations is only allowed with quantization = \"mixed\"")
	}
	switch s.PrecisionSource {
	case "":
		if concrete {
			add(m, "serving.quantization %q requires precision_source declared or published_weights", q)
		}
	case "declared", "published_weights":
		if !concrete {
			add(m, "serving.precision_source %q requires a concrete quantization", s.PrecisionSource)
		}
	default:
		add(m, "serving.precision_source %q must be declared or published_weights", s.PrecisionSource)
	}
	if s.BaseCheckpoint != "" && !validBaseCheckpoint(s.BaseCheckpoint) {
		add(m, "serving.base_checkpoint %q must be a Hugging Face repo id (org/name) or vendor release id from a known public model vendor", s.BaseCheckpoint)
	}
}

// publicSafetyProblems flags values that look like infrastructure details or
// credentials. Everything under catalog/models is published.
func publicSafetyProblems(values ...string) []string {
	var out []string
	for _, f := range values {
		lower := strings.ToLower(f)
		for _, term := range forbiddenTerms {
			if strings.Contains(lower, term) {
				out = append(out, fmt.Sprintf("value %q contains forbidden public-safety term %q", f, term))
			}
		}
		if ipv4Re.MatchString(f) {
			out = append(out, fmt.Sprintf("value %q looks like an IP address", f))
		}
		if secretKeyRe.MatchString(f) {
			out = append(out, fmt.Sprintf("value %q looks like a credential", f))
		}
	}
	return out
}

func validateUniqueness(models []Model) []error {
	var errs []error
	type owner struct{ id, rel string }
	byLower := map[string]owner{}
	byNorm := map[string]owner{}
	claim := func(key string, table map[string]owner, o owner, what, value string) {
		if key == "" {
			return
		}
		if prev, ok := table[key]; ok && prev.id != o.id {
			errs = append(errs, fmt.Errorf("%s: %s %q collides with %s (%s)", o.rel, what, value, prev.id, prev.rel))
			return
		}
		table[key] = o
	}
	// IDs first so alias collisions always report against the canonical owner.
	for _, m := range models {
		o := owner{m.ID, m.RelPath}
		if prev, ok := byLower[strings.ToLower(m.ID)]; ok {
			errs = append(errs, fmt.Errorf("%s: id %q duplicates %s (%s)", m.RelPath, m.ID, prev.id, prev.rel))
			continue
		}
		claim(strings.ToLower(m.ID), byLower, o, "id", m.ID)
		claim(config.NormalizeModelKeyWithoutPublicIDs(m.ID), byNorm, o, "id (normalized)", m.ID)
	}
	for _, m := range models {
		o := owner{m.ID, m.RelPath}
		for _, a := range m.Aliases {
			claim(strings.ToLower(a), byLower, o, "alias", a)
			claim(config.NormalizeModelKeyWithoutPublicIDs(a), byNorm, o, "alias (normalized)", a)
		}
	}
	return errs
}

// toRouteConfig projects registry metadata onto the gateway route schema. It
// never sets credentials, URLs, or upstream topology.
func toRouteConfig(m Model) config.RouterBackendModelConfig {
	customTools := m.Capabilities.CustomTools
	discoveryEnrich := false
	c := config.RouterBackendModelConfig{
		ID:              m.ID,
		Aliases:         append([]string(nil), m.Aliases...),
		OwnedBy:         m.OwnedBy,
		MaxOutputTokens: m.MaxOutputTokens,
		ContextWindow:   m.ContextWindow,
		Vision:          m.Capabilities.Vision,
		Reasoning:       m.Capabilities.Reasoning,
		ReasoningField:  m.Capabilities.ReasoningField,
		Tools:           m.Capabilities.Tools,
		CustomTools:     &customTools,
		ResponseFormat:  m.Capabilities.ResponseFormat,
		CreatedAt:       m.Created,
		// Registry-verified metadata is authoritative; discovery must not
		// overwrite it for registry-backed routes.
		DiscoveryEnrich: &discoveryEnrich,
	}
	if len(m.Capabilities.SupportedReasoningEfforts) > 0 {
		c.SupportedReasoningEfforts = append([]string(nil), m.Capabilities.SupportedReasoningEfforts...)
	}
	if len(m.Capabilities.ReasoningEffortMap) > 0 {
		c.ReasoningEffortMap = make(map[string]string, len(m.Capabilities.ReasoningEffortMap))
		for k, v := range m.Capabilities.ReasoningEffortMap {
			c.ReasoningEffortMap[k] = v
		}
	}
	return c
}

// resolveModelByKey finds the registry model whose public_id, id, or alias
// matches key exactly (case-insensitive) or under gateway model-key
// normalization.
func resolveModelByKey(models []Model, key string) (Model, bool) {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, m := range models {
		if (m.PublicID != "" && strings.ToLower(m.PublicID) == lower) || strings.ToLower(m.ID) == lower {
			return m, true
		}
		for _, a := range m.Aliases {
			if strings.ToLower(a) == lower {
				return m, true
			}
		}
	}
	norm := config.NormalizeModelKeyWithoutPublicIDs(key)
	if norm == "" {
		return Model{}, false
	}
	for _, m := range models {
		if config.NormalizeModelKeyWithoutPublicIDs(m.ID) == norm {
			return m, true
		}
		for _, a := range m.Aliases {
			if config.NormalizeModelKeyWithoutPublicIDs(a) == norm {
				return m, true
			}
		}
	}
	return Model{}, false
}

// findRoot walks up from start until it finds a directory containing catalog/models.
func findRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(registryDir))); err == nil && st.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not find catalog/models in any parent directory; pass -root")
		}
		dir = parent
	}
}

// modelForPathArg maps a catalog/models/... TOML path to its loaded model.
func modelForPathArg(models []Model, arg string) (Model, bool) {
	p := path.Clean(filepath.ToSlash(arg))
	p = strings.TrimPrefix(p, registryDir+"/")
	for _, m := range models {
		if m.RelPath == p {
			return m, true
		}
	}
	return Model{}, false
}
