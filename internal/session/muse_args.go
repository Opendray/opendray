package session

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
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

// museDevPromptValue returns the JSON value of a developer-prompt fragment
// starting at args[i] and how many tokens it spans (0 when args[i] is not
// one). Accepts "-c k=v", "--config k=v", "--config=k=v" and "-ck=v".
func museDevPromptValue(args []string, i int) (string, int) {
	a := args[i]
	if isMuseConfigFlag(a) && i+1 < len(args) && strings.HasPrefix(args[i+1], museDeveloperPromptKey) {
		return strings.TrimPrefix(args[i+1], museDeveloperPromptKey), 2
	}
	for _, p := range []string{"--config=", "-c"} {
		if strings.HasPrefix(a, p+museDeveloperPromptKey) {
			return strings.TrimPrefix(a, p+museDeveloperPromptKey), 1
		}
	}
	return "", 0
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
	for i := 0; i < len(args); i++ {
		if v, n := museDevPromptValue(args, i); n > 0 {
			values = append(values, decodeMuseString(v))
			i += n - 1
		}
	}
	if len(values) <= 1 {
		return args
	}
	merged := MuseDeveloperPromptArgs(strings.Join(values, "\n\n---\n\n"))
	out := make([]string, 0, len(args))
	placed := false
	for i := 0; i < len(args); i++ {
		if _, n := museDevPromptValue(args, i); n > 0 {
			i += n - 1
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

// museInjectionBoolFlags / every -c pair are what a muse integration session
// may not pass in its request args: the spawn profile owns MCP, system prompt
// and permissions (see stripInjectionFlags). Muse takes MCP servers and the
// developer prompt as -c settings, and -c can also rewrite permissions and
// hooks, so every -c / --config pair is removed, not just the known keys.
var museInjectionBoolFlags = map[string]bool{
	"--yolo":             true,
	"--disable-approval": true,
	"--disable-sandbox":  true,
	"--trust-workspace":  true,
}

// stripMuseInjectionArgs removes muse's injection-capable flags from an
// integration session's request args. Handles "-c v", "--config v",
// "--config=v" and the attached "-cv" form.
func stripMuseInjectionArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		name := a
		if eq := strings.IndexByte(a, '='); eq >= 0 {
			name = a[:eq]
		}
		switch {
		case museInjectionBoolFlags[name]:
			continue
		case a == "-c" || a == "--config":
			if i+1 < len(args) {
				i++
			}
			continue
		case strings.HasPrefix(a, "--config=") || (strings.HasPrefix(a, "-c") && len(a) > 2 && !strings.HasPrefix(a, "--")):
			continue
		}
		out = append(out, a)
	}
	return out
}

// dropMuseResumeWithoutSessionLog removes an injected `resume --last` when
// the args also carry --no-session-log: muse refuses to resume without
// session logging, so the restart would fail instead of starting fresh.
func dropMuseResumeWithoutSessionLog(args []string) []string {
	noLog := false
	for _, a := range args {
		if a == "--no-session-log" {
			noLog = true
			break
		}
	}
	if !noLog {
		return args
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "resume" && i+1 < len(args) && args[i+1] == "--last" {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// museHasRetainedSession reports whether muse holds a retained session for
// workDir, so a restart can resume it. muse has no listing command for
// retained sessions, so this asks `muse export --last` (which fails with
// "no retained sessions found for this workspace" when there is none) and
// discards the export. Any failure — muse missing, timeout, no session —
// means "start fresh", which is always safe. Swappable for tests.
var museHasRetainedSession = func(ctx context.Context, workDir string) bool {
	bin, err := exec.LookPath("muse")
	if err != nil || workDir == "" {
		return false
	}
	tmp, err := os.MkdirTemp("", "opendray-muse-probe-*")
	if err != nil {
		return false
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, bin, "export", "--last", "--redacted", "--out", filepath.Join(tmp, "probe.json"))
	cmd.Dir = workDir
	return cmd.Run() == nil
}
