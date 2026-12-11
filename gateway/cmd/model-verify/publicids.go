package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// Public model IDs (#117) are the short buyer-facing names (glm-5.3-flash,
// qwen3-coder-30b). Each model TOML declares one; rate-card orphans may.
//
// A public ID is matched exactly (case-insensitive, trimmed, with an optional
// leading malibu/), never through namespace or suffix normalization, so no
// other spelling changes how it resolves. The lock file makes every public ID
// permanent: once assigned it keeps resolving to the same catalog key, even
// after its model is retired, and cannot be reassigned.
const (
	gatewayPublicIDsFile     = "gateway/internal/config/public_model_ids_gen.go"
	coordinatorPublicIDsFile = "coordinator/internal/billing/public_model_ids_gen.go"
	publicIDLockFile         = "catalog/public-model-ids.lock.json"
	publicIDMapFile          = "public-model-ids.json"
	publicIDLockSchema       = "malibu.public-model-ids-lock.v1"
	publicIDMapSchema        = "malibu.public-model-ids.v1"
	maxPublicIDLength        = 64
)

var (
	publicIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)
	// NormalizeModelKey strips these, so a public ID ending in one would
	// read as a quant or a free SKU of another name.
	publicIDForbiddenSuffixes = []string{"-free", "-mxfp4-q8", "-4bit", "-8bit"}
)

type publicIDLockDoc struct {
	SchemaVersion string            `json:"schema_version"`
	Comment       string            `json:"comment"`
	PublicIDs     map[string]string `json:"public_ids"`
}

// loadPublicIDLock reads the append-only public ID lock (absent: empty).
func loadPublicIDLock(root string) (map[string]string, error) {
	lock, err := loadPublicIDLockFile(filepath.Join(root, filepath.FromSlash(publicIDLockFile)))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	return lock, err
}

// CheckPublicIDLockAppendOnly fails when the current lock drops or changes
// any entry of the base revision's lock. Regeneration cannot catch that on
// its own: once a model's TOML is gone too, the lock only matches itself.
func CheckPublicIDLockAppendOnly(base, current map[string]string) []error {
	var errs []error
	for _, p := range sortedKeys(base) {
		got, ok := current[p]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: public_id %q was removed; locked public IDs are permanent", publicIDLockFile, p))
		case got != base[p]:
			errs = append(errs, fmt.Errorf("%s: public_id %q changed from %q to %q; locked public IDs cannot be reassigned", publicIDLockFile, p, base[p], got))
		}
	}
	return errs
}

func loadPublicIDLockFile(path string) (map[string]string, error) {
	raw, err := readBoundedFile(path, maxArtifactBytes)
	if err != nil {
		return nil, err
	}
	var doc publicIDLockDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", publicIDLockFile, err)
	}
	if doc.SchemaVersion != publicIDLockSchema {
		return nil, fmt.Errorf("%s: schema_version must be %q", publicIDLockFile, publicIDLockSchema)
	}
	if doc.PublicIDs == nil {
		doc.PublicIDs = map[string]string{}
	}
	return doc.PublicIDs, nil
}

type publicIDSource struct {
	publicID string
	owner    string // registry file, orphan id, or the lock, for messages
	target   string // catalog key (a fixed point of NormalizeModelKey)
}

// currentPublicIDSources lists the public IDs the registry declares now.
func currentPublicIDSources(reg *Registry) []publicIDSource {
	out := make([]publicIDSource, 0, len(reg.Models)+len(reg.Orphans))
	for _, m := range reg.Models {
		out = append(out, publicIDSource{publicID: m.PublicID, owner: m.RelPath, target: config.NormalizeModelKeyWithoutPublicIDs(m.ID)})
	}
	for _, o := range reg.Orphans {
		if o.PublicID != "" {
			out = append(out, publicIDSource{publicID: o.PublicID, owner: orphansFileName + " " + o.ID, target: config.NormalizeModelKeyWithoutPublicIDs(o.ID)})
		}
	}
	return out
}

// mergedPublicIDs is the lock plus every current declaration: the full,
// permanent public ID -> catalog key map.
func mergedPublicIDs(reg *Registry) map[string]string {
	out := make(map[string]string, len(reg.PublicIDLock))
	for p, target := range reg.PublicIDLock {
		out[p] = target
	}
	for _, src := range currentPublicIDSources(reg) {
		if _, locked := out[src.publicID]; !locked && src.publicID != "" {
			out[src.publicID] = src.target
		}
	}
	return out
}

// ValidatePublicIDs enforces the #117 invariants over the lock and the
// registry: each public ID is a clean lowercase name, unique, never
// reassigned, and either already resolves to its own catalog key or is not a
// spelling any existing identity (registry id or alias, orphan, rate-card
// row) uses or already resolves to. The last rule is what keeps every
// legacy ID's resolution unchanged.
func ValidatePublicIDs(reg *Registry, rowKeys []string) []error {
	var errs []error
	claimed := map[string]string{} // lowercase identity -> its spelling
	claim := func(id string) {
		if k := strings.ToLower(strings.TrimSpace(id)); k != "" {
			if _, ok := claimed[k]; !ok {
				claimed[k] = id
			}
		}
	}
	for _, m := range reg.Models {
		claim(m.ID)
		for _, a := range m.Aliases {
			claim(a)
		}
	}
	for _, o := range reg.Orphans {
		claim(o.ID)
	}
	for _, row := range rowKeys {
		if row != rateCardDefaultRow {
			claim(row)
		}
	}

	sources := currentPublicIDSources(reg)
	for p, target := range reg.PublicIDLock {
		sources = append(sources, publicIDSource{publicID: p, owner: publicIDLockFile, target: target})
	}
	seen := map[string]publicIDSource{}
	for _, src := range sources {
		p := src.publicID
		if p == "" {
			errs = append(errs, fmt.Errorf("%s: public_id is required", src.owner))
			continue
		}
		if len(p) > maxPublicIDLength || !publicIDRe.MatchString(p) {
			errs = append(errs, fmt.Errorf("%s: public_id %q must match %s and be at most %d characters", src.owner, p, publicIDRe.String(), maxPublicIDLength))
			continue
		}
		bad := false
		for _, suffix := range publicIDForbiddenSuffixes {
			if strings.HasSuffix(p, suffix) {
				errs = append(errs, fmt.Errorf("%s: public_id %q must not end in %q", src.owner, p, suffix))
				bad = true
			}
		}
		if bad {
			continue
		}
		if config.NormalizeModelKeyWithoutPublicIDs(src.target) != src.target {
			errs = append(errs, fmt.Errorf("%s: catalog key %q is not a fixed point of NormalizeModelKey", src.owner, src.target))
			continue
		}
		if prev, dup := seen[p]; dup {
			if prev.target != src.target {
				if prev.owner == publicIDLockFile || src.owner == publicIDLockFile {
					errs = append(errs, fmt.Errorf("%s: public_id %q is locked to %q and cannot be reassigned to %q", src.owner, p, prev.target, src.target))
				} else {
					errs = append(errs, fmt.Errorf("%s: public_id %q collides with %s", src.owner, p, prev.owner))
				}
			} else if prev.owner != publicIDLockFile && src.owner != publicIDLockFile {
				errs = append(errs, fmt.Errorf("%s: public_id %q collides with %s", src.owner, p, prev.owner))
			}
			continue
		}
		seen[p] = src
		if config.NormalizeModelKeyWithoutPublicIDs(p) == src.target {
			continue // already resolves; no table entry
		}
		if other, taken := claimed[p]; taken {
			errs = append(errs, fmt.Errorf("%s: public_id %q is an existing identity (%q) that resolves to %q, not %q", src.owner, p, other, config.NormalizeModelKeyWithoutPublicIDs(other), src.target))
		} else if norm := config.NormalizeModelKeyWithoutPublicIDs(p); claimed[norm] != "" {
			errs = append(errs, fmt.Errorf("%s: public_id %q already resolves to existing identity %q, not %q", src.owner, p, norm, src.target))
		}
	}
	return errs
}

// publicIDTable is the generated exact public ID -> catalog key table: only
// public IDs that do not already resolve to their catalog key.
func publicIDTable(reg *Registry) map[string]string {
	out := map[string]string{}
	for p, target := range mergedPublicIDs(reg) {
		if config.NormalizeModelKeyWithoutPublicIDs(p) != target {
			out[p] = target
		}
	}
	return out
}

// catalogKeyToPublicIDTable maps each active model/orphan catalog key to its
// clean public model ID (#117), for gateway GET /v1/models publishing. Fails
// closed if two entries normalize to the same catalog key with different
// public IDs.
func catalogKeyToPublicIDTable(reg *Registry) (map[string]string, error) {
	out := map[string]string{}
	add := func(id, publicID string) error {
		if publicID == "" {
			return nil
		}
		key := config.NormalizeModelKeyWithoutPublicIDs(id)
		if prev, exists := out[key]; exists && prev != publicID {
			return fmt.Errorf("catalog key %q maps to conflicting public_ids %q and %q", key, prev, publicID)
		}
		out[key] = publicID
		return nil
	}
	for _, o := range reg.Orphans {
		if err := add(o.ID, o.PublicID); err != nil {
			return nil, err
		}
	}
	for _, m := range reg.Models {
		if err := add(m.ID, m.PublicID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// BuildPublicIDsGo renders the generated table for one Go package. The
// gateway and the coordinator must normalize alike for one table to serve
// both; TestExactModelKeyAliasesMatchCoordinator and the golden corpus pin that.
func BuildPublicIDsGo(reg *Registry, pkg string) ([]byte, error) {
	table := publicIDTable(reg)
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "// Code generated by gateway/cmd/model-verify -write from catalog/models public_id fields and %s. DO NOT EDIT.\n\n", publicIDLockFile)
	fmt.Fprintf(&buf, "package %s\n\n", pkg)
	buf.WriteString("// publicModelIDs maps each clean public model ID (#117) that does not\n")
	buf.WriteString("// already normalize to its catalog key onto that key. Keys are matched\n")
	buf.WriteString("// exactly (lowercased, trimmed, optional leading malibu/).\n")
	buf.WriteString("var publicModelIDs = map[string]string{\n")
	for _, k := range sortedKeys(table) {
		fmt.Fprintf(&buf, "\t%q: %q,\n", k, table[k])
	}
	buf.WriteString("}\n")
	if pkg == "config" {
		reverse, err := catalogKeyToPublicIDTable(reg)
		if err != nil {
			return nil, err
		}
		buf.WriteString("\n// catalogKeyToPublicID maps each registered catalog key onto its clean\n")
		buf.WriteString("// public model ID (#117) for GET /v1/models.\n")
		buf.WriteString("var catalogKeyToPublicID = map[string]string{\n")
		for _, k := range sortedKeys(reverse) {
			fmt.Fprintf(&buf, "\t%q: %q,\n", k, reverse[k])
		}
		buf.WriteString("}\n")
	}
	return format.Source(buf.Bytes())
}

// BuildPublicIDLock renders the append-only lock: the merged map.
func BuildPublicIDLock(reg *Registry) ([]byte, error) {
	return marshalArtifact(publicIDLockDoc{
		SchemaVersion: publicIDLockSchema,
		Comment:       "Append-only (#117): a public ID, once assigned, keeps its catalog key forever. model-verify -write adds new entries; never edit or delete one.",
		PublicIDs:     mergedPublicIDs(reg),
	})
}

type publicIDMapEntry struct {
	PublicID       string `json:"public_id"`
	CatalogKey     string `json:"catalog_key"`
	RegistryID     string `json:"registry_id,omitempty"`
	ResolvesNative bool   `json:"resolves_without_table"`
	Retired        bool   `json:"retired"`
}

// BuildPublicIDMap renders catalog/dist/public-model-ids.json: every public
// ID with its catalog key and registry id, for GET /v1/models and clients.
func BuildPublicIDMap(reg *Registry) ([]byte, error) {
	current := map[string]string{}
	for _, m := range reg.Models {
		current[m.PublicID] = m.ID
	}
	for _, o := range reg.Orphans {
		if o.PublicID != "" {
			current[o.PublicID] = o.ID
		}
	}
	merged := mergedPublicIDs(reg)
	entries := make([]publicIDMapEntry, 0, len(merged))
	for _, p := range sortedKeys(merged) {
		id, live := current[p]
		entries = append(entries, publicIDMapEntry{
			PublicID:       p,
			CatalogKey:     merged[p],
			RegistryID:     id,
			ResolvesNative: config.NormalizeModelKeyWithoutPublicIDs(p) == merged[p],
			Retired:        !live,
		})
	}
	return marshalArtifact(struct {
		SchemaVersion string             `json:"schema_version"`
		Comment       string             `json:"comment"`
		Models        []publicIDMapEntry `json:"models"`
	}{publicIDMapSchema, generatedArtifactsComment, entries})
}
