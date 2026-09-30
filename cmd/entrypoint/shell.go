package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// shellCommand returns the command line that runs script under shell, and
// a cleanup for any script file it wrote (#23). The shells GitHub knows run
// with GitHub's flags; sh, bash and python take the script as an argument
// (-c), which is how drawbar has always run them. Anything else is a
// `command [options] {0}` template, as on GitHub: the script is written to a
// file in tmpDir (RUNNER_TEMP) and {0} replaced by its path, or the path
// appended when the template has no {0}. An empty shell is `sh -e`, as
// drawbar has always run a step that sets none.
func shellCommand(shell, script, tmpDir string) (argv []string, cleanup func(), err error) {
	noop := func() {}
	ext := ""
	switch shell {
	case "", "sh":
		return []string{"/bin/sh", "-e", "-c", script}, noop, nil
	case "bash":
		// --noprofile --norc keeps behavior reproducible across base
		// images; -eo pipefail so upstream failures in pipelines aren't
		// swallowed (bug 020).
		return []string{"/bin/bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script}, noop, nil
	case "python":
		return []string{"python3", "-c", script}, noop, nil
	case "pwsh":
		shell, ext = `pwsh -command ". '{0}'"`, ".ps1"
	case "cmd", "powershell":
		return nil, nil, fmt.Errorf("shell %s runs only on Windows", shell)
	}

	words, err := splitShellTemplate(shell)
	if err != nil {
		return nil, nil, fmt.Errorf("shell %q: %w", shell, err)
	}
	if len(words) == 0 {
		return nil, nil, fmt.Errorf("shell %q: no command", shell)
	}
	if tmpDir == "" {
		tmpDir = os.TempDir()
	}
	f, err := os.CreateTemp(tmpDir, "drawbar-step-*"+ext)
	if err != nil {
		return nil, nil, fmt.Errorf("writing the step's script: %w", err)
	}
	path := f.Name()
	cleanup = func() { os.Remove(path) }
	_, werr := f.WriteString(script)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		cleanup()
		return nil, nil, fmt.Errorf("writing the step's script: %w", werr)
	}
	// Readable by whatever user the template's command runs as.
	_ = os.Chmod(path, 0o755)

	replaced := false
	for i, w := range words {
		if strings.Contains(w, "{0}") {
			words[i] = strings.ReplaceAll(w, "{0}", path)
			replaced = true
		}
	}
	if !replaced {
		words = append(words, path)
	}
	return words, cleanup, nil
}

// splitShellTemplate splits a shell template into words the way a POSIX
// shell would, honoring single and double quotes and backslash escapes
// outside single quotes.
func splitShellTemplate(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	var quote rune
	escaped := false
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\\':
			escaped, inWord = true, true
		case quote == '"':
			if r == '"' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	if escaped {
		return nil, fmt.Errorf("trailing backslash")
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}

// resolveWorkDir returns a step's working-directory as an absolute path:
// wd itself when absolute, else wd under the workspace (workspaceRoot when
// workspace is empty).
func resolveWorkDir(workspace, wd string) string {
	if filepath.IsAbs(wd) {
		return filepath.Clean(wd)
	}
	if workspace == "" {
		workspace = workspaceRoot
	}
	return filepath.Join(workspace, wd)
}

// checkWorkDir reports a step's working-directory that isn't a directory.
func checkWorkDir(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("working-directory %s does not exist", dir)
		}
		return fmt.Errorf("working-directory %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("working-directory %s is not a directory", dir)
	}
	return nil
}
