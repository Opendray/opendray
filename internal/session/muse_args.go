package session

import (
	"encoding/json"
	"strings"
)

// museDeveloperPromptKey is the Muse Code setting that carries extra
// developer-prompt text for one run (`muse -c run.developer_prompt=<json>`).
const museDeveloperPromptKey = "run.developer_prompt="

// MuseDeveloperPromptArgs returns one `-c run.developer_prompt=<json>`
// fragment holding text. -c values are JSON, so text is JSON-encoded.
func MuseDeveloperPromptArgs(text string) []string {
	data, _ := json.Marshal(text)
	return []string{"-c", museDeveloperPromptKey + string(data)}
}

// isMuseConfigFlag reports whether tok is Muse's -c / --config flag.
func isMuseConfigFlag(tok string) bool {
	return tok == "-c" || tok == "--config"
}

// CoalesceMuseDeveloperPrompt merges every `-c run.developer_prompt=<json>`
// pair in args into one pair holding all values joined by a separator.
// Muse refuses a repeated -c key, but several independent spawn
// injections (skill index, memory guidance, banners, carryover,
// integration prompt) each emit their own fragment, and a caller may pass
// one more in the request args. The merged pair takes the position of the
// first one. A value that is not a JSON string is used verbatim.
//
// Args with zero or one fragment are returned unchanged, so this is a
// safe no-op for every non-muse provider.
func CoalesceMuseDeveloperPrompt(args []string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if isMuseConfigFlag(args[i]) && strings.HasPrefix(args[i+1], museDeveloperPromptKey) {
			values = append(values, decodeMuseString(strings.TrimPrefix(args[i+1], museDeveloperPromptKey)))
			i++
		}
	}
	if len(values) <= 1 {
		return args
	}
	merged := MuseDeveloperPromptArgs(strings.Join(values, "\n\n---\n\n"))
	out := make([]string, 0, len(args))
	placed := false
	for i := 0; i < len(args); i++ {
		if i+1 < len(args) && isMuseConfigFlag(args[i]) && strings.HasPrefix(args[i+1], museDeveloperPromptKey) {
			i++
			if !placed {
				out = append(out, merged...)
				placed = true
			}
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func decodeMuseString(raw string) string {
	var s string
	if err := json.Unmarshal([]byte(raw), &s); err == nil {
		return s
	}
	return raw
}
