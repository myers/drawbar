package types

import (
	"fmt"
	"strings"
)

// maxScriptNameRunes is how much of a run: script's first line a derived
// step name keeps.
const maxScriptNameRunes = 80

// StepDisplayName is the name a step or composite part is shown under in
// the job log, following GitHub's fallback: its name:, else "Run <uses>",
// else "Run <first non-empty line of run:>" (cut at 80 characters), else
// its id:, else "Step <n>" (#25).
//
// Everything is taken from the unevaluated template, so a secret's value
// never becomes a name: a script's `${{ secrets.X }}` stays a template.
func StepDisplayName(name, uses, run, id string, n int) string {
	if s := strings.TrimSpace(name); s != "" {
		return s
	}
	if s := strings.TrimSpace(uses); s != "" {
		return "Run " + s
	}
	for _, line := range strings.Split(run, "\n") {
		if s := strings.TrimSpace(line); s != "" {
			if r := []rune(s); len(r) > maxScriptNameRunes {
				s = string(r[:maxScriptNameRunes]) + "..."
			}
			return "Run " + s
		}
	}
	if s := strings.TrimSpace(id); s != "" {
		return s
	}
	return fmt.Sprintf("Step %d", n)
}

// StageDisplayName is the name of a step's pre or post stage: "Pre <name>"
// or "Post <name>"; the main stage is the step's own name.
func StageDisplayName(stage, name string) string {
	switch stage {
	case StagePre:
		return "Pre " + name
	case StagePost:
		return "Post " + name
	}
	return name
}
