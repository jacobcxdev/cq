package dots

import (
	"context"
	_ "embed"
	"strings"
	"time"

	"github.com/jacobcxdev/cq/internal/modelregistry"
	"github.com/jacobcxdev/cq/internal/userdirs"
)

//go:embed native_model_picker.js
var nativeModelPickerJS string

// Refresh new windows through the existing native worker. Presentation
// failures must not affect launch, catalogue replies, or model selection.
func installModelPickerHeadings(ctx context.Context, evaluator NativeEvaluator) {
	roots, err := userdirs.Default()
	if err != nil {
		return
	}
	entries, _ := pickerCatalogue(roots)
	if len(entries) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = evaluator.EvaluateAll(ctx, modelPickerScript(entries))
}

// The renderer exposes model labels, not IDs. Only pass public labels and
// provider names to the renderer. Never pass raw model metadata.
func modelPickerScript(entries []modelregistry.Entry) string {
	providers := map[modelregistry.Provider]string{
		modelregistry.ProviderCodex:      "OpenAI",
		modelregistry.ProviderZAI:        "Z.ai",
		modelregistry.ProviderGrok:       "xAI",
		modelregistry.ProviderOpenCodeGo: "OpenCode Go",
	}
	var labels [][2]string
	for _, entry := range entries {
		name := providers[entry.Provider]
		if name == "" || entry.ID == "" {
			continue
		}
		labels = append(labels, [2]string{entry.ID, name})
		if entry.DisplayName != "" && entry.DisplayName != entry.ID {
			labels = append(labels, [2]string{entry.DisplayName, name})
		}
	}
	return strings.Replace(nativeModelPickerJS, "MODEL_LABELS", nativeJSON(labels), 1)
}
