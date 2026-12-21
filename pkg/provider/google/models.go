package google

import "strings"

// LiveThinkingModels require an explicit thinking level. Entries match model
// families, including models/ prefixes and dated variants.
var LiveThinkingModels = []string{
	"gemini-3.8-live-extended-thinking",
}

var LiveTranscriptionModels = []string{
	"transcribe-live",
}

var liveTranslationModels = []string{
	"gemini-4-live-translate",
}

var AffectiveDialogModels = []string{
	"gemini-2.5-flash-native-audio",
	"gemini-2.5-flash-live",
}

// ClientContentInterruptModels support cancellation with an empty clientContent
// update. This is distinct from affective dialog and native voice barge-in.
var ClientContentInterruptModels = []string{
	"gemini-2.5-flash-native-audio",
	"gemini-2.5-flash-live",
}

// heliumModels covers gemini-helium and its gemini-4-helium alias.
var heliumModels = []string{
	"gemini-helium",
	"gemini-4-helium",
}

// isLyriaModel reports a Lyria music model (lyria-3.5, lyria-4), which runs
// through Interactions instead of the TTS path. Live music models
// (lyria-realtime-*) are not served by the synthesizer.
func isLyriaModel(model string) bool {
	model = strings.ToLower(strings.TrimPrefix(model, "models/"))
	return strings.HasPrefix(model, "lyria-") && !strings.HasPrefix(model, "lyria-realtime")
}

func matchesModel(model string, patterns []string) bool {
	model = strings.ToLower(model)
	for _, pattern := range patterns {
		if strings.Contains(model, pattern) {
			return true
		}
	}
	return false
}
