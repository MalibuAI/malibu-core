package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
)

// defaultCoordinatorConfigPath is the tracked coordinator config whose
// billing.routed_rate_card prices routed models outside the signed card
// (SPEC-005 §5.6.1). Its rows count as rate-card rows for pricing parity.
const defaultCoordinatorConfigPath = "coordinator/dist/coordinator.yaml"

const maxCoordinatorConfigBytes = 4 << 20

// routedKeyRe is the coordinator's own rule for routed keys (lowercase,
// trimmed); parity compares keys lowercased, so a valid key always matches.
var routedKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*$`)

// LoadRoutedRateCardKeys returns the row keys of billing.routed_rate_card in a
// coordinator yaml. It is a narrow reader for the layout the release tooling
// also reads: column-0 `billing:`, `routed_rate_card:` at indent 2, rows at
// indent 4. An absent card reads as no rows; a missing file is an error.
func LoadRoutedRateCardKeys(p string) ([]string, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCoordinatorConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCoordinatorConfigBytes {
		return nil, fmt.Errorf("coordinator config exceeds %d bytes", maxCoordinatorConfigBytes)
	}
	return parseRoutedRateCardKeys(raw)
}

func parseRoutedRateCardKeys(raw []byte) ([]string, error) {
	var keys []string
	seen := map[string]bool{}
	inBilling, inRouted, found := false, false, 0
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), maxCoordinatorConfigBytes)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 && (i == 0 || line[i-1] == ' ') {
			line = line[:i]
		}
		line = strings.TrimRight(line, " \r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.Contains(line, "\t") {
			if inRouted {
				return nil, errors.New("billing.routed_rate_card: tabs are not permitted")
			}
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		body := strings.TrimSpace(line)
		switch {
		case indent == 0:
			inBilling, inRouted = body == "billing:", false
		case inBilling && !inRouted && indent != 2 && strings.HasPrefix(body, "routed_rate_card:"):
			// A reindented card would otherwise read as zero rows and show up
			// later as unpriced models; name the real cause instead.
			return nil, fmt.Errorf("billing.routed_rate_card: expected at indent 2, found at indent %d", indent)
		case inBilling && indent == 2:
			inRouted = false
			if strings.HasPrefix(body, "routed_rate_card:") {
				found++
				switch strings.TrimSpace(strings.TrimPrefix(body, "routed_rate_card:")) {
				case "":
					inRouted = true
				case "{}":
				default:
					return nil, errors.New("billing.routed_rate_card must be a block mapping or {}")
				}
			}
		case inRouted && indent == 4:
			if !strings.HasSuffix(body, ":") {
				return nil, fmt.Errorf("billing.routed_rate_card: unexpected entry %q", body)
			}
			key := strings.TrimSpace(strings.TrimSuffix(body, ":"))
			if len(key) >= 2 && (key[0] == '"' || key[0] == '\'') && key[len(key)-1] == key[0] {
				key = key[1 : len(key)-1]
			}
			if !routedKeyRe.MatchString(key) {
				return nil, fmt.Errorf("billing.routed_rate_card: key %q is outside the lowercase model-key grammar", key)
			}
			if seen[key] {
				return nil, fmt.Errorf("billing.routed_rate_card: duplicate row %q", key)
			}
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if found > 1 {
		return nil, errors.New("billing.routed_rate_card appears more than once")
	}
	sort.Strings(keys)
	return keys, nil
}

// mergeRowKeys returns the union of the signed and routed row keys, sorted.
func mergeRowKeys(signed, routed []string) []string {
	set := map[string]bool{}
	for _, k := range signed {
		set[k] = true
	}
	for _, k := range routed {
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
