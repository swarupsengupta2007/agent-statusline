package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every case renders against a synthetic home on a frozen clock and is compared
// byte for byte with testdata/golden. The goldens were produced by the Python and
// bash statuslines this binary replaced; see README.md.

var frozenNow = float64(time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC).Unix())

// world is one synthetic machine: a HOME plus whatever the case puts in it.
type world struct {
	t    *testing.T
	root string
	home string
	env  map[string]string
	// live keeps the real /proc visible, for cases that spawn a fake harness.
	live bool
	// sleepers are killed when the case ends.
	sleepers []*exec.Cmd
}

type golden struct {
	name  string
	args  []string
	stdin string
	env   map[string]string
	setup func(w *world)
	// between runs after each render when runs > 1, to grow a ledger.
	between func(w *world)
	runs    int
	// json compares decoded values: number spelling is not part of the contract.
	json bool
	// pty runs under a real terminal of this "cols rows" size; watch adds a SIGINT
	// after a second, and repeated identical frames are collapsed.
	pty   string
	watch bool
}

var goldens []golden

func register(cases ...golden) { goldens = append(goldens, cases...) }

var binPath string

func TestMain(m *testing.M) {
	if os.Getenv("AGENT_STATUSLINE_TEST_SLEEP") == "1" {
		select {}
	}
	dir, err := os.MkdirTemp("", "agent-statusline-bin")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	binPath = filepath.Join(dir, "agent-statusline")
	build := exec.Command("go", "build", "-o", binPath, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		panic(string(out))
	}
	os.Exit(m.Run())
}

func newWorld(t *testing.T, g golden) *world {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, root: root, home: filepath.Join(root, "home"), env: map[string]string{}}
	must(t, os.MkdirAll(w.home, 0o755))
	if g.setup != nil {
		g.setup(w)
	}
	t.Cleanup(func() {
		for _, c := range w.sleepers {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	return w
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) path(rel string) string { return filepath.Join(w.home, rel) }

// write puts a file under HOME, aged seconds before the frozen clock.
func (w *world) write(rel, content string, age float64) string {
	w.t.Helper()
	p := w.path(rel)
	must(w.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(w.t, os.WriteFile(p, []byte(content), 0o644))
	w.age(rel, age)
	return p
}

func (w *world) age(rel string, age float64) {
	w.t.Helper()
	when := time.Unix(int64(frozenNow-age), 0)
	must(w.t, os.Chtimes(w.path(rel), when, when))
}

func (w *world) json(rel string, v any, age float64) string {
	w.t.Helper()
	raw, err := json.Marshal(v)
	must(w.t, err)
	return w.write(rel, string(raw)+"\n", age)
}

func (w *world) lines(rel string, age float64, recs ...any) string {
	w.t.Helper()
	var b strings.Builder
	for _, r := range recs {
		if s, ok := r.(string); ok {
			b.WriteString(s)
		} else {
			raw, err := json.Marshal(r)
			must(w.t, err)
			b.Write(raw)
		}
		b.WriteByte('\n')
	}
	return w.write(rel, b.String(), age)
}

// Fixed dates keep commit hashes, and so detached-HEAD output, stable.
const gitDate = "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z"

// git makes a repository at rel. Every option a statusline can show is a flag.
func (w *world) git(rel, branch string, commits int) string {
	w.t.Helper()
	dir := w.path(rel)
	must(w.t, os.MkdirAll(dir, 0o755))
	run := func(args ...string) {
		w.t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "HOME="+w.home, "GIT_CONFIG_NOSYSTEM=1", gitDate, "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
		if out, err := cmd.CombinedOutput(); err != nil {
			w.t.Fatalf("git %v: %s", args, out)
		}
	}
	run("init", "-q", "-b", branch)
	for i := 0; i < commits; i++ {
		run("commit", "-q", "--allow-empty", "-m", fmt.Sprintf("c%d", i))
	}
	return dir
}

func (w *world) gitRun(rel string, args ...string) {
	w.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", w.path(rel), "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+w.home, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		w.t.Fatalf("git %v: %s", args, out)
	}
}

// sleeper runs a process with the given basename, for pid and /proc checks.
// Symlinking the test binary itself avoids copying /usr/bin/sleep, which is a
// multi-call binary (uutils-coreutils / busybox) on newer distros like Ubuntu
// 26.04 and rejects an unfamiliar argv[0].
func (w *world) sleeper(name string) int {
	w.t.Helper()
	self, err := os.Executable()
	must(w.t, err)
	dir := filepath.Join(w.root, "fakebin")
	must(w.t, os.MkdirAll(dir, 0o755))
	p := filepath.Join(dir, name)
	must(w.t, os.Symlink(self, p))
	cmd := exec.Command(p)
	cmd.Env = append(os.Environ(), "AGENT_STATUSLINE_TEST_SLEEP=1")
	must(w.t, cmd.Start())
	w.sleepers = append(w.sleepers, cmd)
	return cmd.Process.Pid
}

func iso(age float64) string {
	return time.Unix(int64(frozenNow-age), 0).UTC().Format("2006-01-02T15:04:05.000Z")
}

func (w *world) expand(s string) string {
	return strings.NewReplacer("{{HOME}}", w.home, "{{ROOT}}", w.root).Replace(s)
}

func baseEnv(w *world, g golden) []string {
	env := map[string]string{
		"PATH":                 os.Getenv("PATH"),
		"HOME":                 w.home,
		"TZ":                   "Asia/Kolkata",
		"LC_ALL":               "C.UTF-8",
		"AGENT_STATUSLINE_NOW": strconv.FormatFloat(frozenNow, 'f', -1, 64),
	}
	for k, v := range g.env {
		env[k] = w.expand(v)
	}
	for k, v := range w.env {
		env[k] = w.expand(v)
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// runCase renders a case in a fresh world with the given command for each run.
func runCase(t *testing.T, g golden, command func(w *world) (string, []string, []string)) string {
	t.Helper()
	w := newWorld(t, g)
	runs := max(g.runs, 1)
	var out strings.Builder
	for i := 0; i < runs; i++ {
		name, args, extraEnv := command(w)
		if g.pty != "" {
			name, args = ptyWrap(g, name, args)
		}
		cmd := exec.Command(name, args...)
		cmd.Env = append(baseEnv(w, g), extraEnv...)
		cmd.Dir = w.home
		if g.stdin == "<null>" {
			cmd.Stdin = nil
		} else {
			cmd.Stdin = strings.NewReader(w.expand(g.stdin))
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != 0 && code != 2 {
			t.Logf("stderr: %s", stderr.String())
		}
		text := strings.ReplaceAll(stdout.String(), w.root, "{{ROOT}}")
		if g.watch {
			text = collapseFrames(text)
		}
		if g.json {
			text = canonicalJSON(t, text)
		}
		fmt.Fprintf(&out, "%s[exit %d]\n", text, code)
		if g.between != nil && i+1 < runs {
			g.between(w)
		}
	}
	return out.String()
}

// canonicalJSON sorts keys and rounds floats, so a summation order or number
// spelling difference is not a failure.
func canonicalJSON(t *testing.T, text string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, text)
	}
	var round func(v any) any
	round = func(v any) any {
		switch x := v.(type) {
		case float64:
			return math.Round(x*1e6) / 1e6
		case []any:
			for i := range x {
				x[i] = round(x[i])
			}
		case map[string]any:
			// Per-run values: the wall clock at render, a sleeper's pid.
			delete(x, "generatedAt")
			delete(x, "pid")
			for k := range x {
				x[k] = round(x[k])
			}
		}
		return v
	}
	raw, err := json.MarshalIndent(round(v), "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

func ptyWrap(g golden, name string, args []string) (string, []string) {
	quoted := make([]string, 0, len(args)+1)
	for _, a := range append([]string{name}, args...) {
		quoted = append(quoted, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
	}
	cols, rows, _ := strings.Cut(g.pty, " ")
	inner := "stty cols " + cols + " rows " + rows + "; "
	if g.watch {
		inner += "exec timeout -s INT 1 "
	} else {
		inner += "exec "
	}
	return "script", []string{"-qec", inner + strings.Join(quoted, " "), "/dev/null"}
}

// collapseFrames drops consecutive identical watch frames: how many fit in the
// second is timing, not behaviour. Each frame starts by hiding the cursor.
func collapseFrames(text string) string {
	const restore = "\x1b[?7h"
	tail := ""
	if i := strings.Index(text, restore); i >= 0 {
		text, tail = text[:i], text[i:]
	}
	var out []string
	for _, f := range strings.SplitAfter(text, "H\x1b[?25l") {
		if len(out) == 0 || out[len(out)-1] != f {
			out = append(out, f)
		}
	}
	return strings.Join(out, "") + tail
}

// -update rewrites the goldens from the current binary. Use it only for an
// intended output change, then review the testdata diff.
var update = flag.Bool("update", false, "rewrite testdata/golden from the current binary")

func goldenPath(name string) string { return filepath.Join("testdata", "golden", name+".txt") }

func goCommand(g golden) func(w *world) (string, []string, []string) {
	return func(w *world) (string, []string, []string) {
		args := make([]string, len(g.args))
		for i, a := range g.args {
			args[i] = w.expand(a)
		}
		var env []string
		if !w.live {
			env = append(env, "AGENT_STATUSLINE_PROC="+w.path(".noproc"))
		}
		return binPath, args, env
	}
}

func TestGolden(t *testing.T) {
	for _, g := range goldens {
		t.Run(g.name, func(t *testing.T) {
			want, err := os.ReadFile(goldenPath(g.name))
			if err != nil {
				t.Fatalf("no golden: %v", err)
			}
			got := runCase(t, g, goCommand(g))
			if *update && got != string(want) {
				must(t, os.WriteFile(goldenPath(g.name), []byte(got), 0o644))
				return
			}
			if got != string(want) {
				t.Errorf("mismatch\n--- want\n%q\n--- got\n%q\n--- want (raw)\n%s--- got (raw)\n%s", want, got, want, got)
			}
		})
	}
}

// appendTo adds JSONL records to a file under HOME.
func appendTo(w *world, rel string, recs ...any) {
	w.t.Helper()
	f, err := os.OpenFile(w.path(rel), os.O_APPEND|os.O_WRONLY, 0o644)
	must(w.t, err)
	defer f.Close()
	for _, r := range recs {
		raw, err := json.Marshal(r)
		must(w.t, err)
		_, err = f.Write(append(raw, '\n'))
		must(w.t, err)
	}
}
