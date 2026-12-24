package session

import (
	"regexp"
	"strings"
)

// Permission-prompt detection.
//
// A CLI waiting on a tool-approval prompt looks exactly like a finished
// turn to the idle watcher: the PTY goes quiet. The JSONL transcript the
// idle card prefers does not contain the TUI prompt either, so without
// this check a session stalled on "Do you want to proceed?" reads as
// "went idle" and nobody is told it needs a decision. That matters most
// for Claude's auto mode, which pauses for a human after repeated
// classifier blocks, and for its Manual fallback when auto mode is
// unavailable.
//
// Detection reads the live virtual-terminal screen (what the operator
// would see) for Claude's approval dialog: a "Do you want to …" question
// followed by a numbered "1. Yes" option.

// promptContextLines is how many screen lines above the question are
// kept: enough to show the command or file the prompt is about.
const promptContextLines = 7

var (
	promptQuestionRe = regexp.MustCompile(`(?m)Do you want to [^\n]*\?`)
	promptYesRe      = regexp.MustCompile(`(?m)^[\s│|>❯›]*1\.\s+Yes\b`)
)

// permissionPromptOnScreen reports whether screen shows a tool-approval
// prompt, and returns the prompt block (question through the options) so
// the notification can show what is being asked.
func permissionPromptOnScreen(screen string) (bool, string) {
	loc := promptQuestionRe.FindStringIndex(screen)
	if loc == nil {
		return false, ""
	}
	rest := screen[loc[0]:]
	if !promptYesRe.MatchString(rest) {
		return false, ""
	}
	// Show a little context above the question (the command or file the
	// prompt is about) and everything below it, trimmed of blank runs.
	above := strings.Split(screen[:loc[0]], "\n")
	if len(above) > promptContextLines {
		above = above[len(above)-promptContextLines:]
	}
	block := strings.Join(above, "\n") + rest
	return true, strings.TrimSpace(collapseBlankLines(block))
}

// collapseBlankLines squeezes runs of blank lines to one.
func collapseBlankLines(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	blank := false
	for _, l := range lines {
		l = strings.TrimRight(l, " ")
		if strings.TrimSpace(l) == "" {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}
