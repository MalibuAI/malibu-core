// Command model-verify is the conformance verifier and artifact generator for
// the probe-verified canonical model registry (catalog/models/**/*.toml).
//
// Offline mode (default, runs in CI on every PR) validates the TOML schema,
// canonical ID uniqueness, alias collisions, rate-card parity, cross-field
// sanity, and drift between the registry and catalog/dist artifacts.
//
// Live mode (-live) additionally sends executable capability probes to an
// OpenAI-compatible API base using MALIBU_API_KEY from the environment.
//
//	go run ./cmd/model-verify -root ..                 # offline checks
//	go run ./cmd/model-verify -root .. -write          # regenerate catalog/dist
//	go run ./cmd/model-verify -root .. -live -api-base https://api.malibu.tech/v1
//	go run ./cmd/model-verify -root .. -snapshot-routes routes.json \
//	    -snapshot-version 42 -snapshot-generated-at 2026-12-10T00:00:00Z -snapshot-out snap.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("model-verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	root := fs.String("root", "", "repository root containing catalog/models (default: search upward from the working directory)")
	rateCard := fs.String("rate-card", "", "rate-card.json used for pricing parity (default: <root>/"+defaultRateCardPath+")")
	coordConfig := fs.String("coordinator-config", "", "coordinator yaml whose billing.routed_rate_card rows also count for pricing parity (default: <root>/"+defaultCoordinatorConfigPath+")")
	write := fs.Bool("write", false, "regenerate catalog/dist artifacts instead of failing on drift")
	live := fs.Bool("live", false, "run live capability probes (requires MALIBU_API_KEY)")
	apiBase := fs.String("api-base", "https://api.malibu.tech/v1", "OpenAI-compatible API base for -live")
	modelsArg := fs.String("models", "", "comma-separated canonical ids or catalog/models/... TOML paths to probe (default: all active models)")
	concurrency := fs.Int("concurrency", 4, "models probed in parallel")
	timeout := fs.Duration("timeout", 120*time.Second, "per-request timeout for live probes")
	strictMetadata := fs.Bool("strict-metadata", false, "fail live probes on registry vs GET /models metadata drift (default: advisory)")
	public := fs.Bool("public", false, "strip per-check details (status codes, error codes, token counts) from output for public CI logs")
	stampReport := fs.String("stamp-report", "", "probe report JSON; write [verification] blocks for models that passed with unchanged claims")
	stampRunURL := fs.String("stamp-run-url", "", "GitHub Actions run URL that produced -stamp-report")
	reportPath := fs.String("report", "", "write the sanitized JSON probe report to this path")
	lockBase := fs.String("lock-base", "", "public model ID lock from the base revision; fail unless every entry is kept with the same catalog key (#117)")
	snapRoutes := fs.String("snapshot-routes", "", "host-side route topology JSON; emits an unsigned "+routerSnapshotSchemaV1+" body")
	snapOut := fs.String("snapshot-out", "", "output path for -snapshot-routes (default: stdout)")
	snapVersion := fs.Int64("snapshot-version", 0, "snapshot version for -snapshot-routes")
	snapGenAt := fs.String("snapshot-generated-at", "", "RFC 3339 generated_at for -snapshot-routes")
	snapExpAt := fs.String("snapshot-expires-at", "", "optional RFC 3339 expires_at for -snapshot-routes")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected arguments: %v\n", fs.Args())
		return 2
	}

	if *root == "" {
		r, err := findRoot(".")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		*root = r
	}
	if *rateCard == "" {
		*rateCard = filepath.Join(*root, filepath.FromSlash(defaultRateCardPath))
	}
	if *coordConfig == "" {
		*coordConfig = filepath.Join(*root, filepath.FromSlash(defaultCoordinatorConfigPath))
	}

	if *stampReport != "" {
		reg, lerrs := LoadRegistry(*root)
		if len(lerrs) > 0 {
			for _, e := range lerrs {
				fmt.Fprintf(stderr, "FAIL %v\n", e)
			}
			return 1
		}
		raw, err := readBoundedFile(*stampReport, maxProbeResponseByte)
		if err != nil {
			fmt.Fprintf(stderr, "stamp: %v\n", err)
			return 1
		}
		stamped, refused, err := StampVerification(*root, reg, raw, *stampRunURL)
		for _, id := range stamped {
			fmt.Fprintf(stdout, "stamped %s\n", id)
		}
		for _, id := range refused {
			fmt.Fprintf(stderr, "refused %s: claims changed since the probe run\n", id)
		}
		if err != nil {
			fmt.Fprintf(stderr, "stamp: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "run with -write to regenerate catalog/dist")
		return 0
	}

	if *lockBase != "" {
		base, err := loadPublicIDLockFile(*lockBase)
		if err != nil {
			fmt.Fprintf(stderr, "FAIL lock base: %v\n", err)
			return 1
		}
		current, err := loadPublicIDLock(*root)
		if err != nil {
			fmt.Fprintf(stderr, "FAIL %v\n", err)
			return 1
		}
		if errs := CheckPublicIDLockAppendOnly(base, current); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(stderr, "FAIL %v\n", e)
			}
			return 1
		}
		fmt.Fprintf(stdout, "public model ID lock OK: %d base entries kept, %d total\n", len(base), len(current))
		return 0
	}

	reg, errs := LoadRegistry(*root)
	errs = append(errs, ValidateRegistry(reg, time.Now().UTC())...)
	rows, err := LoadRateCardRowKeys(*rateCard)
	if err == nil {
		// Routed models priced by billing.routed_rate_card (SPEC-005 §5.6.1)
		// are priced as much as signed rows: the coordinator bills them and
		// /v1/rate-card?include_routed=1 publishes them.
		routed, rErr := LoadRoutedRateCardKeys(*coordConfig)
		if rErr != nil {
			err = fmt.Errorf("coordinator config %s: %w", *coordConfig, rErr)
		} else {
			rows = mergeRowKeys(rows, routed)
		}
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("rate card: %w", err))
	} else {
		errs = append(errs, ValidateRateCardParity(reg, rows)...)
		errs = append(errs, ValidatePublicIDs(reg, rows)...)
	}
	if len(errs) == 0 {
		arts, aErr := Artifacts(reg)
		switch {
		case aErr != nil:
			errs = append(errs, aErr)
		case *write:
			if wErr := WriteArtifacts(*root, arts); wErr != nil {
				errs = append(errs, wErr)
			} else {
				fmt.Fprintf(stdout, "wrote %d generated artifacts\n", len(arts))
			}
		default:
			errs = append(errs, CheckArtifacts(*root, arts)...)
		}
	}
	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(stderr, "FAIL %v\n", e)
		}
		fmt.Fprintf(stderr, "model registry: %d problem(s)\n", len(errs))
		return 1
	}
	routed := 0
	for _, m := range reg.Models {
		if m.Routed() {
			routed++
		}
	}
	fmt.Fprintf(stdout, "model registry OK: %d models (%d router-backed), %d rate-card rows, %d flagged orphans\n", len(reg.Models), routed, len(rows), len(reg.Orphans))

	if *snapRoutes != "" {
		raw, err := readBoundedFile(*snapRoutes, maxRouteTopologyBytes)
		if err != nil {
			fmt.Fprintf(stderr, "snapshot routes: %v\n", err)
			return 1
		}
		out, unrouted, err := BuildRouterSnapshot(reg, raw, snapshotOptions{Version: *snapVersion, GeneratedAt: *snapGenAt, ExpiresAt: *snapExpAt})
		if err != nil {
			fmt.Fprintf(stderr, "snapshot: %v\n", err)
			return 1
		}
		for _, id := range unrouted {
			fmt.Fprintf(stderr, "note: active router-backed model %q has no route in the topology\n", id)
		}
		if *snapOut == "" {
			_, _ = stdout.Write(out)
		} else if err := writePrivateFile(*snapOut, out); err != nil {
			fmt.Fprintf(stderr, "snapshot: %v\n", err)
			return 1
		}
	}

	if !*live {
		return 0
	}
	base, err := validateAPIBase(*apiBase)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	targets, err := selectModels(reg, *modelsArg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if len(targets) == 0 {
		fmt.Fprintln(stdout, "no registry models selected for live probes")
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	rep, err := RunProbes(ctx, probeConfig{
		APIBase:     base,
		APIKey:      strings.TrimSpace(os.Getenv("MALIBU_API_KEY")),
		Concurrency: *concurrency,
		Timeout:     *timeout,

		StrictMetadata: *strictMetadata,
		FullRun:        strings.TrimSpace(*modelsArg) == "",
		AllModels:      reg.Models,
		Public:         *public,
	}, targets)
	if err != nil {
		fmt.Fprintf(stderr, "live probes: %v\n", err)
		return 1
	}
	for _, id := range rep.UnregisteredLive {
		fmt.Fprintf(stdout, "UNREGISTERED %s (served by GET /models, no registry entry)\n", id)
	}
	for _, m := range rep.Models {
		state := "unverified"
		if m.Verified {
			state = "verified"
		}
		if m.Blocking {
			state += ", blocking"
		}
		fmt.Fprintf(stdout, "%-11s %s [%s]", strings.ToUpper(m.Result), m.ID, state)
		if m.Reason != "" {
			fmt.Fprintf(stdout, " (%s)", m.Reason)
		}
		fmt.Fprintln(stdout)
		for _, c := range m.Checks {
			if !c.Pass {
				label := ""
				if c.Advisory {
					label = " (advisory)"
				}
				line := "        - " + c.Name + label
				if c.Detail != "" {
					line += ": " + c.Detail
				}
				fmt.Fprintln(stdout, line)
			}
		}
	}
	if *reportPath != "" {
		raw, err := json.MarshalIndent(rep, "", "  ")
		if err == nil {
			err = os.WriteFile(*reportPath, append(raw, '\n'), 0o644)
		}
		if err != nil {
			fmt.Fprintf(stderr, "report: %v\n", err)
			return 1
		}
	}
	if summary := os.Getenv("GITHUB_STEP_SUMMARY"); summary != "" {
		if f, err := os.OpenFile(summary, os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			_, _ = f.WriteString(rep.SummaryMarkdown())
			_ = f.Close()
		}
	}
	if rep.Failed() {
		return 1
	}
	return 0
}

func readBoundedFile(p string, limit int64) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", p, limit)
	}
	return raw, nil
}

// selectModels resolves -models to registry entries; empty selects every
// active model. Paths of deleted TOML files are ignored so PR diffs can be
// passed through unchanged.
func selectModels(reg *Registry, arg string) ([]Model, error) {
	if strings.TrimSpace(arg) == "" {
		var out []Model
		for _, m := range reg.Models {
			if m.Status == statusActive {
				out = append(out, m)
			}
		}
		return out, nil
	}
	seen := map[string]bool{}
	var out []Model
	for _, raw := range strings.Split(arg, ",") {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		var m Model
		var ok bool
		if strings.HasSuffix(item, ".toml") {
			if m, ok = modelForPathArg(reg.Models, item); !ok {
				continue
			}
		} else {
			for _, cand := range reg.Models {
				if cand.ID == item {
					m, ok = cand, true
					break
				}
			}
			if !ok {
				return nil, fmt.Errorf("-models: %q is not a canonical registry id", item)
			}
		}
		if !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	return out, nil
}

// writePrivateFile writes operator-only output (snapshot topology) with 0600
// permissions via a temp file and rename, never following a symlink target.
func writePrivateFile(p string, data []byte) error {
	if st, err := os.Lstat(p); err == nil && !st.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file", p)
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".model-verify-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp.Name(), 0o600)
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), p)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}
