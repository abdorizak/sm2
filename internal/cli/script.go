package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/abdorizak/sm2/internal/pm2"
)

// startTarget is what `sm2 start` was asked to run.
type startTarget struct {
	name    string
	command string // a shell command line
}

var ecosystemFile = regexp.MustCompile(`(?i)\.config\.(js|cjs|mjs)$`)

// resolveTarget works out the app name and command from start's positional
// arguments:
//
//	start web -- npm start          name, then its command
//	start app.js [-- args]          a script file; the name comes from the file
//	start npm --name web -- start   --name given: every argument is the command
//
// workdir is where the app will run; interpreter and name are the flag values.
func resolveTarget(args []string, name, interpreter, workdir string) (startTarget, error) {
	first, rest := args[0], args[1:]

	if script, ok := findScript(first, workdir); ok && (interpreter != "" || isScriptStart(first, rest)) {
		cmd, err := scriptCommand(script, interpreter, rest, workdir)
		if err != nil {
			return startTarget{}, err
		}
		if name == "" {
			base := filepath.Base(first)
			if name = strings.TrimSuffix(base, filepath.Ext(base)); name == "" {
				name = base
			}
		}
		return startTarget{name, cmd}, nil
	}
	if interpreter != "" {
		return startTarget{}, fmt.Errorf("--interpreter needs a script file, but %q was not found", first)
	}
	if name != "" {
		return startTarget{name, strings.Join(args, " ")}, nil
	}
	if len(rest) > 0 {
		return startTarget{first, strings.Join(rest, " ")}, nil
	}
	if strings.Contains(first, "/") || pm2.Interpreter(first) != "" {
		return startTarget{}, fmt.Errorf("script %q not found", first)
	}
	return startTarget{}, fmt.Errorf("provide a command: 'sm2 start <name> -- <cmd> [args]', 'sm2 start <script file>' or --cmd \"<cmd>\"")
}

// isScriptStart tells `start app.js -- --flag` (run the file, with arguments)
// from `start api -- ./api` (an app that happens to share a file's name).
func isScriptStart(first string, rest []string) bool {
	if len(rest) == 0 {
		return true
	}
	if !strings.Contains(first, "/") && pm2.Interpreter(first) == "" {
		return false
	}
	for _, a := range rest {
		if filepath.Base(a) == filepath.Base(first) {
			return false // `start app.js -- node app.js`: a full command
		}
	}
	return true
}

// findScript locates a script file in workdir, or else relative to where sm2
// was run, and returns a path that is valid from workdir.
func findScript(path, workdir string) (string, bool) {
	isFile := func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && info.Mode().IsRegular()
	}
	if filepath.IsAbs(path) {
		return path, isFile(path)
	}
	if isFile(filepath.Join(workdir, path)) {
		return path, true
	}
	if abs, err := filepath.Abs(path); err == nil && isFile(abs) {
		return abs, true
	}
	return "", false
}

// scriptCommand builds the command line that runs a script file.
func scriptCommand(script, interpreter string, args []string, workdir string) (string, error) {
	if interpreter == "" {
		if ecosystemFile.MatchString(script) {
			return "", fmt.Errorf("%s looks like a pm2 ecosystem file; convert it with: sm2 import %s", script, script)
		}
		switch strings.ToLower(filepath.Ext(script)) {
		case ".yaml", ".yml", ".toml", ".json":
			return "", fmt.Errorf("%s is not a script; apply an sm2 config with: sm2 config reload -c %s", script, script)
		}
		interpreter = pm2.Interpreter(script)
	}

	var parts []string
	if interpreter != "" && interpreter != "none" {
		prog := strings.Fields(interpreter)[0]
		if _, err := exec.LookPath(prog); err != nil {
			return "", fmt.Errorf("%s needs %q, which is not on your PATH; choose another with --interpreter", script, prog)
		}
		parts = append(parts, interpreter, pm2.Quote(script))
	} else {
		full := script
		if !filepath.IsAbs(full) {
			full = filepath.Join(workdir, script)
		}
		if info, err := os.Stat(full); err != nil {
			return "", err
		} else if info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("%s is not executable; run chmod +x on it or pass --interpreter", script)
		}
		if !strings.Contains(script, "/") {
			script = "./" + script // sh only searches PATH for bare names
		}
		parts = append(parts, pm2.Quote(script))
	}
	for _, a := range args {
		parts = append(parts, pm2.Quote(a))
	}
	return strings.Join(parts, " "), nil
}
