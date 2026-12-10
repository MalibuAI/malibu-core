package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const (
	defaultRateCardPath = "catalog/static/rate-card.json"
	maxRateCardBytes    = 4 << 20
	rateCardDefaultRow  = "default"
)

// LoadRateCardRowKeys returns the row keys of a signed rate-card.json feed.
func LoadRateCardRowKeys(p string) ([]string, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRateCardBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRateCardBytes {
		return nil, fmt.Errorf("rate card exceeds %d bytes", maxRateCardBytes)
	}
	var doc struct {
		Rows map[string]json.RawMessage `json:"rows"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("rate card decode: %w", err)
	}
	if len(doc.Rows) == 0 {
		return nil, errors.New("rate card has no rows")
	}
	keys := make([]string, 0, len(doc.Rows))
	for k := range doc.Rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, nil
}

// ValidateRateCardParity enforces that every non-deprecated registry model has
// a pricing row (by id or alias) and that every rate-card row maps to a
// registry model or is explicitly flagged in rate-card-orphans.toml.
func ValidateRateCardParity(reg *Registry, rowKeys []string) []error {
	var errs []error
	priced := map[string]bool{}
	rowSet := map[string]struct{}{}
	for _, row := range rowKeys {
		rowSet[strings.ToLower(row)] = struct{}{}
		if row == rateCardDefaultRow {
			continue
		}
		if m, ok := resolveModelByKey(reg.Models, row); ok {
			priced[m.ID] = true
		}
	}
	for _, m := range reg.Models {
		if m.Status == statusDeprecated {
			continue
		}
		if !priced[m.ID] {
			errs = append(errs, fmt.Errorf("%s: active model %q has no rate-card row for its id or any alias", m.RelPath, m.ID))
		}
	}

	orphanSet := map[string]struct{}{}
	for i, o := range reg.Orphans {
		key := strings.ToLower(strings.TrimSpace(o.ID))
		if key == "" || strings.TrimSpace(o.ID) != o.ID {
			errs = append(errs, fmt.Errorf("%s: orphan[%d] id must be non-empty without surrounding whitespace", orphansFileName, i))
			continue
		}
		for _, problem := range publicSafetyProblems(o.ID, o.Reason) {
			errs = append(errs, fmt.Errorf("%s: orphan[%d]: %s", orphansFileName, i, problem))
		}
		if len(strings.TrimSpace(o.Reason)) < 10 {
			errs = append(errs, fmt.Errorf("%s: orphan %q needs a reason", orphansFileName, o.ID))
		}
		if _, dup := orphanSet[key]; dup {
			errs = append(errs, fmt.Errorf("%s: orphan %q is listed twice", orphansFileName, o.ID))
		}
		orphanSet[key] = struct{}{}
		if _, ok := rowSet[key]; !ok {
			errs = append(errs, fmt.Errorf("%s: orphan %q is no longer in the rate card; remove it", orphansFileName, o.ID))
		}
		if m, ok := resolveModelByKey(reg.Models, o.ID); ok {
			errs = append(errs, fmt.Errorf("%s: orphan %q resolves to registry model %q; remove it", orphansFileName, o.ID, m.ID))
		}
	}
	for _, row := range rowKeys {
		if row == rateCardDefaultRow {
			continue
		}
		if _, ok := resolveModelByKey(reg.Models, row); ok {
			continue
		}
		if _, ok := orphanSet[strings.ToLower(row)]; ok {
			continue
		}
		errs = append(errs, fmt.Errorf("rate card row %q maps to no registry model; add a model TOML or flag it in %s/%s", row, registryDir, orphansFileName))
	}
	return errs
}
