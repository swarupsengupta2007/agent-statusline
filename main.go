// agent-statusline renders the status line for Claude Code, Codex CLI,
// Cursor CLI, Antigravity (AGY), and Grok Build. One static binary; a flag
// picks the harness.
package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	"github.com/swarupsengupta2007/agent-statusline/internal/claude"
	"github.com/swarupsengupta2007/agent-statusline/internal/codex"
	"github.com/swarupsengupta2007/agent-statusline/internal/cursor"
	"github.com/swarupsengupta2007/agent-statusline/internal/gemini"
	"github.com/swarupsengupta2007/agent-statusline/internal/grok"
)

var version = "dev"

func buildVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return version
}

var harnesses = map[string]func([]string) int{
	"claude":       claude.Statusline,
	"claude-usage": claude.Usage,
	"codex":        codex.Main,
	"cursor":       cursor.Main,
	"gemini":       gemini.Main,
	"grok":         grok.Main,
}

const usage = `Usage: agent-statusline <harness> [options]

Harness (exactly one):
  -claude        Claude Code statusline (reads the payload on stdin)
  -claude-usage  Estimated weekly/monthly $ for a Claude profile
  -codex         Codex HUD strip (once, or -watch in a herdr/tmux pane)
  -cursor        Cursor CLI status line (reads the payload on stdin)
  -gemini        AGY status line (-tui for its status row, or standalone from disk)
  -grok          Grok status line (-tui for its status row, or standalone)

Other:
  -version       Print binary version and exit

Run with a harness and -h for its options.
`

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Printf("agent-statusline %s\n", buildVersion())
		return
	}
	var picked []string
	rest := make([]string, 0, len(os.Args))
	for _, arg := range os.Args[1:] {
		if name := strings.TrimLeft(arg, "-"); strings.HasPrefix(arg, "-") && harnesses[name] != nil {
			picked = append(picked, name)
			continue
		}
		rest = append(rest, arg)
	}
	if len(picked) != 1 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	os.Exit(harnesses[picked[0]](rest))
}
