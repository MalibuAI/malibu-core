package router

import (
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// annotateModelServingPrecision adds the catalog [serving] precision to each
// GET /v1/models entry whose model declares one (SPEC-006 §5.3): top-level
// `quantization`, `quantizations` (only when "mixed") and `precision_source`.
// Entries without [serving] carry none of them. The values come only from the
// compiled catalog table, never from the coordinator or upstream, and name no
// supplier, checkpoint or endpoint. Run it before public IDs are published so
// each entry still carries the id the gateway and coordinator route on.
func annotateModelServingPrecision(body map[string]any) {
	data, _ := body["data"].([]any)
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		delete(entry, "quantization")
		delete(entry, "quantizations")
		delete(entry, "precision_source")
		if mod, _ := entry["modality"].(string); mod == "image" || mod == "video" {
			continue
		}
		id, _ := entry["id"].(string)
		if strings.TrimSpace(id) == "" {
			continue
		}
		sp, ok := config.ServingPrecisionFor(id)
		if !ok || sp.Quantization == "" {
			continue
		}
		entry["quantization"] = sp.Quantization
		if sp.Quantization == "mixed" && len(sp.Quantizations) > 0 {
			entry["quantizations"] = sp.Quantizations
		}
		source := sp.PrecisionSource
		if source == "" {
			source = "unknown"
		}
		entry["precision_source"] = source
	}
}
