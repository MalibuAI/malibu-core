package journal

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// legacyScan is the full-scan reducer Scan used before the in-memory index,
// kept verbatim (minus logging, metrics and the "-rN" tie-break below) as the reference the index is
// checked against. It reads every segment on every call.
func legacyScan(dir string) (ScanResult, error) {
	names, err := legacySegmentNames(dir)
	if err != nil {
		return ScanResult{}, err
	}
	var result ScanResult
	sealed := map[Key]bool{}
	quarantined := map[Key]bool{}
	effects := map[Key]Record{}
	seenEffect := map[Key]bool{}
	ambiguousCancelBase := map[Key]string{}
	var order []Key
	segmentKeys := map[string][]Key{}
	var lineScratch []byte

	for _, name := range names {
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return ScanResult{}, fmt.Errorf("open segment %s: %w", path, err)
		}
		state := SegmentState{Name: name}
		if info, statErr := f.Stat(); statErr == nil {
			state.ModTime = info.ModTime()
		}
		br := bufio.NewReaderSize(f, scanReadBufferBytes)
		for {
			var line []byte
			var terminated bool
			var readErr error
			line, lineScratch, terminated, readErr = readJournalLine(br, lineScratch)
			if readErr != nil && readErr != io.EOF {
				_ = f.Close()
				return ScanResult{}, fmt.Errorf("read segment %s: %w", path, readErr)
			}
			if !terminated {
				if len(line) > 0 {
					result.TornTails++
				}
				break
			}
			if len(line) > 0 && line[len(line)-1] == '\n' {
				line = line[:len(line)-1]
			}
			if len(bytes.TrimSpace(line)) == 0 {
				if readErr == io.EOF {
					break
				}
				continue
			}
			var rec Record
			if err := json.Unmarshal(line, &rec); err != nil || rec.Version != RecordVersion {
				result.Malformed++
				if readErr == io.EOF {
					break
				}
				continue
			}
			key := rec.Key()
			switch rec.Kind {
			case KindEffect:
				result.Effects++
				state.Effects++
				if !seenEffect[key] {
					seenEffect[key] = true
					order = append(order, key)
					if rec.Effect == EffectRoutedClose && rec.RoutedSettleReason == RoutedSettleReasonAdmitRetryAmbiguous {
						if i := strings.LastIndex(rec.RequestID, RoutedHoldRequestIDInfix); i > 0 {
							ambiguousCancelBase[key] = rec.RequestID[:i]
						}
					}
					if !sealed[key] && !quarantined[key] {
						effects[key] = rec
					}
				}
				segmentKeys[name] = append(segmentKeys[name], key)
			case KindSeal:
				result.Seals++
				sealed[key] = true
				delete(effects, key)
			case KindQuarantine:
				quarantined[key] = true
				delete(effects, key)
			default:
				result.Malformed++
			}
			if readErr == io.EOF {
				break
			}
		}
		_ = f.Close()
		result.Segments = append(result.Segments, state)
	}

	for _, key := range order {
		if key.Effect == EffectRoutedOfflineAdmit {
			result.RoutedOfflineAdmitKeys = append(result.RoutedOfflineAdmitKeys, key)
		}
		if base, ok := ambiguousCancelBase[key]; ok {
			result.RoutedOfflineAdmitKeys = append(result.RoutedOfflineAdmitKeys,
				Key{AccountID: key.AccountID, RequestID: base, Effect: EffectRoutedOfflineAdmit})
		}
		if sealed[key] || quarantined[key] {
			continue
		}
		result.Unsealed = append(result.Unsealed, effects[key])
	}
	for i := range result.Segments {
		for _, key := range segmentKeys[result.Segments[i].Name] {
			if quarantined[key] {
				result.Segments[i].Quarantined++
				continue
			}
			if !sealed[key] {
				result.Segments[i].Unsealed++
			}
		}
	}
	result.Quarantined = len(quarantined)
	return result, nil
}

func legacySegmentNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	type seg struct {
		name  string
		stamp int64
	}
	segs := make([]seg, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, segmentPrefix) || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(name, segmentPrefix), segmentSuffix)
		stampRaw, _, _ := strings.Cut(trimmed, "-")
		stamp, err := strconv.ParseInt(stampRaw, 10, 64)
		if err != nil {
			stamp = 1<<62 - 1
		}
		segs = append(segs, seg{name: name, stamp: stamp})
	}
	// One deviation from the pre-index ordering: segments renamed "-rN"
	// (a name that did not exist before the index) sort right after the
	// segment they collided with, as segLess orders them.
	sort.Slice(segs, func(a, b int) bool {
		return segLess(segs[a].stamp, segs[a].name, segs[b].stamp, segs[b].name)
	})
	names := make([]string, 0, len(segs))
	for _, s := range segs {
		names = append(names, s.name)
	}
	return names, nil
}

// dirBytes sums the sizes of dir's segment files.
func dirBytes(dir string) (int64, error) {
	files, err := listSegments(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, f := range files {
		total += f.size
	}
	return total, nil
}
