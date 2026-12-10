package journal

import (
	"fmt"
	"strings"
)

// ScanDir is Scan for a journal directory that is NOT opened. Open creates
// and chmods the directory and probes it for writability; ScanDir does none
// of that: it only reads segment files. It takes no lock, opens no segment
// for writing and seals nothing, so an operator tool (gateway
// -journal-status) can inspect a directory that a live gateway, or nobody,
// owns. A missing directory scans empty.
func ScanDir(dir string) (ScanResult, error) {
	if strings.TrimSpace(dir) == "" {
		return ScanResult{}, fmt.Errorf("settlement journal: dir must be set")
	}
	// Scan reads only j.dir; the zero-value journal has no open segment.
	return (&Journal{dir: dir}).Scan()
}
