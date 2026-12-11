// Command demand-rank reads authoritative settled demand events, catalog model
// specs, and optional prior smoothing state to emit a deterministic, anti-gamed
// demand-rank.json feed.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/demand"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "demand-rank: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("demand-rank", flag.ContinueOnError)
	modelsPath := fs.String("models", "", "path to JSON map of model_key -> ModelSpec")
	eventsPath := fs.String("events", "", "path to JSON array of SignalEvent")
	prevStatePath := fs.String("prev-state", "", "optional path to previous state JSON")
	outFeedPath := fs.String("out", "", "path to write demand-rank.json")
	outStatePath := fs.String("out-state", "", "optional path to write updated state JSON")
	nowStr := fs.String("now", "", "optional RFC3339 timestamp (defaults to current UTC time)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *modelsPath == "" || *eventsPath == "" || *outFeedPath == "" {
		return fmt.Errorf("--models, --events, and --out are required")
	}

	now := time.Now().UTC()
	if *nowStr != "" {
		parsed, err := time.Parse(time.RFC3339, *nowStr)
		if err != nil {
			return fmt.Errorf("parse --now: %w", err)
		}
		now = parsed.UTC()
	}

	modelsBytes, err := os.ReadFile(*modelsPath)
	if err != nil {
		return fmt.Errorf("read models: %w", err)
	}
	var models map[string]demand.ModelSpec
	if err := json.Unmarshal(modelsBytes, &models); err != nil {
		return fmt.Errorf("parse models: %w", err)
	}

	eventsBytes, err := os.ReadFile(*eventsPath)
	if err != nil {
		return fmt.Errorf("read events: %w", err)
	}
	var events []demand.SignalEvent
	if err := json.Unmarshal(eventsBytes, &events); err != nil {
		return fmt.Errorf("parse events: %w", err)
	}

	var prev *demand.PreviousState
	if *prevStatePath != "" {
		stateBytes, err := os.ReadFile(*prevStatePath)
		if err != nil {
			return fmt.Errorf("read prev-state: %w", err)
		}
		var loaded demand.PreviousState
		if err := json.Unmarshal(stateBytes, &loaded); err != nil {
			return fmt.Errorf("parse prev-state: %w", err)
		}
		prev = &loaded
	}

	res, err := demand.Aggregate(now, demand.DefaultParams(), models, events, prev)
	if err != nil {
		return fmt.Errorf("aggregate: %w", err)
	}

	feedBytes, err := res.Feed.MarshalDeterministicJSON()
	if err != nil {
		return fmt.Errorf("marshal feed: %w", err)
	}
	if err := writeAtomic(*outFeedPath, append(feedBytes, '\n'), 0o644); err != nil {
		return fmt.Errorf("write feed: %w", err)
	}

	if *outStatePath != "" {
		stateBytes, err := json.MarshalIndent(res.NextState, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal state: %w", err)
		}
		if err := writeAtomic(*outStatePath, append(stateBytes, '\n'), 0o600); err != nil {
			return fmt.Errorf("write state: %w", err)
		}
	}
	return nil
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-demand-rank-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
