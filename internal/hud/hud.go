// Package hud holds what the harness statuslines genuinely share. Formatting
// that differs per harness (dollars, durations, bars, span ends) stays in the
// harness package: the variants are deliberate, not drift to be merged here.
package hud

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	Reset   = "\x1b[0m"
	Dim     = "\x1b[2m"
	Bold    = "\x1b[1m"
	Cyan    = "\x1b[36m"
	Green   = "\x1b[32m"
	Yellow  = "\x1b[33m"
	Magenta = "\x1b[35m"
	Red     = "\x1b[31m"
	Blue    = "\x1b[34m"
	// SoftSpanEnd clears intensity/underline/fg but keeps the background, so a
	// painted strip never flashes the terminal default between fragments.
	SoftSpanEnd = "\x1b[22;23;24;25;27;28;29;39m"
)

// ---------------------------------------------------------------------------
// ANSI / width
// ---------------------------------------------------------------------------

var (
	sgrRE       = regexp.MustCompile("\x1b\\[[0-9;]*m")
	sgrAnchored = regexp.MustCompile("^\x1b\\[[0-9;]*m")
)

// Paint wraps text in an SGR span when colour is on.
func Paint(text, code string, on bool) string {
	if on && text != "" {
		return code + text + Reset
	}
	return text
}

// VisibleLen counts code points outside SGR sequences. It is not a display
// width: wide characters count as one, as they always have in these HUDs.
func VisibleLen(text string) int {
	return utf8.RuneCountInString(sgrRE.ReplaceAllString(text, ""))
}

// ClipANSI truncates to maxVis visible cells, preserving SGR, and appends an
// ellipsis (when there is room for one) followed by tail.
func ClipANSI(text string, maxVis int, tail string) string {
	if maxVis <= 0 {
		return ""
	}
	if VisibleLen(text) <= maxVis {
		return text
	}
	budget := maxVis
	if maxVis > 1 {
		budget = maxVis - 1
	}
	var out strings.Builder
	vis := 0
	for i := 0; i < len(text) && vis < budget; {
		if text[i] == 0x1b {
			if m := sgrAnchored.FindString(text[i:]); m != "" {
				out.WriteString(m)
				i += len(m)
				continue
			}
		}
		_, n := utf8.DecodeRuneInString(text[i:])
		out.WriteString(text[i : i+n])
		vis++
		i += n
	}
	if maxVis > 1 {
		out.WriteString("…")
	}
	out.WriteString(tail)
	return out.String()
}

// Runes returns the first n code points of s.
func Runes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// Shorten collapses whitespace, then cuts to width with an ellipsis.
func Shorten(text string, width int) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= width {
		return text
	}
	return strings.TrimRightFunc(Runes(text, max(1, width-1)), unicode.IsSpace) + "…"
}

// Repeat is strings.Repeat that tolerates a negative count.
func Repeat(s string, n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(s, n)
}

// ---------------------------------------------------------------------------
// Numbers
// ---------------------------------------------------------------------------

// Round rounds halves to even, like the Python round() these HUDs were built on.
func Round(x float64) int {
	return int(math.RoundToEven(x))
}

// FormatTokens renders a token count: 950, 1.2k, 45k, 1.3M.
func FormatTokens(n float64) string {
	switch {
	case math.IsNaN(n) || n < 0:
		return "0"
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", n/1_000_000)
	case n >= 10_000:
		return strconv.Itoa(Round(n/1000)) + "k"
	case n >= 1000:
		return fmt.Sprintf("%.1fk", n/1000)
	}
	return strconv.Itoa(Round(n))
}

// ---------------------------------------------------------------------------
// Loosely typed JSON
// ---------------------------------------------------------------------------

// Obj returns v as an object, or an empty one.
func Obj(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// List returns v as an array, or nil.
func List(v any) []any {
	l, _ := v.([]any)
	return l
}

// Num returns v as a number. Booleans are not numbers.
func Num(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok
}

// F returns v as a number, or 0.
func F(v any) float64 {
	f, _ := v.(float64)
	return f
}

// I returns v truncated to an integer, or 0.
func I(v any) int64 {
	f, _ := v.(float64)
	return int64(f)
}

// Truthy is Python truthiness over decoded JSON.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Or returns the first truthy value, else the last one.
func Or(vs ...any) any {
	for _, v := range vs {
		if Truthy(v) {
			return v
		}
	}
	if len(vs) == 0 {
		return nil
	}
	return vs[len(vs)-1]
}

// Str renders a decoded JSON scalar as text.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ParseObject decodes a JSON object; anything else comes back empty.
func ParseObject(raw []byte) map[string]any {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

// ReadJSON decodes a JSON file, returning nil when unreadable or invalid.
func ReadJSON(path string) any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

// KeyOrder returns an object's keys in document order, for the few places
// where "first match" has always meant insertion order.
func KeyOrder(raw []byte) []string {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return keys
		}
		s, ok := k.(string)
		if !ok {
			return keys
		}
		keys = append(keys, s)
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// ---------------------------------------------------------------------------
// Time
// ---------------------------------------------------------------------------

// Now is the wall clock in epoch seconds. AGENT_STATUSLINE_NOW pins it so the
// golden tests can render countdowns deterministically.
func Now() float64 {
	if raw := os.Getenv("AGENT_STATUSLINE_NOW"); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			return f
		}
	}
	return float64(time.Now().UnixNano()) / 1e9
}

// Mtime returns a file's modification time in epoch seconds.
func Mtime(fi os.FileInfo) float64 {
	return float64(fi.ModTime().UnixNano()) / 1e9
}

// Epoch converts epoch seconds to a time.
func Epoch(sec float64) time.Time {
	whole := math.Floor(sec)
	return time.Unix(int64(whole), int64((sec-whole)*1e9))
}

// LocalFixed is now in the local zone at its current offset. The calendar
// windows are computed in that fixed offset, not the zone's rules, so a DST
// change inside the window does not move its start.
func LocalFixed(now float64) time.Time {
	t := Epoch(now).Local()
	_, off := t.Zone()
	return t.In(time.FixedZone(t.Format("MST"), off))
}

var isoNaive = []string{
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04",
	"2006-01-02",
}

// ParseISO parses an ISO-8601 timestamp to epoch seconds. naive is the zone for
// a timestamp that carries none: local in most HUDs, UTC in claude-usage.
func ParseISO(s string, naive *time.Location) (float64, bool) {
	if s == "" {
		return 0, false
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z07"} {
		if t, err := time.Parse(layout, s); err == nil {
			return float64(t.UnixNano()) / 1e9, true
		}
	}
	for _, layout := range isoNaive {
		if t, err := time.ParseInLocation(layout, s, naive); err == nil {
			return float64(t.UnixNano()) / 1e9, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Terminal
// ---------------------------------------------------------------------------

// IsTTY reports whether fd is a terminal. /dev/null is a character device but
// not a terminal, which is why this is an ioctl and not a mode check.
func IsTTY(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// Winsize returns (rows, cols), or zeros when fd is not a terminal.
func Winsize(fd int) (int, int) {
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil {
		return 0, 0
	}
	return int(ws.Row), int(ws.Col)
}

// TermCols looks at stdout, then stdin, then falls back to $COLUMNS.
func TermCols() int {
	for _, fd := range []int{1, 0} {
		if _, cols := Winsize(fd); cols >= 20 {
			return cols
		}
	}
	raw, ok := os.LookupEnv("COLUMNS")
	if !ok {
		return 80
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 80
	}
	return max(20, n)
}

// TermRows prefers the launcher's authoritative pane height in envName: a pane
// that reports a single row through TIOCGWINSZ may be taller than that.
func TermRows(envName string) int {
	raw := strings.TrimSpace(os.Getenv(envName))
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	for _, fd := range []int{1, 0} {
		if rows, _ := Winsize(fd); rows > 0 {
			return rows
		}
	}
	raw, ok := os.LookupEnv("LINES")
	if !ok {
		return 1
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 1
	}
	return max(1, n)
}

// StdinReady polls stdin for input (or EOF) for up to timeout.
func StdinReady(timeout time.Duration) bool {
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, int(timeout.Milliseconds()))
		if err == unix.EINTR {
			continue
		}
		return err == nil && n > 0 && fds[0].Revents&unix.POLLNVAL == 0
	}
}

// Cbreak stops the terminal echoing Enter into a HUD pane; call the result to
// undo it. It does nothing when stdin is not a terminal.
func Cbreak() func() {
	old, err := unix.IoctlGetTermios(0, unix.TCGETS)
	if err != nil {
		return func() {}
	}
	raw := *old
	raw.Lflag &^= unix.ECHO | unix.ICANON
	raw.Iflag &^= unix.ICRNL
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if unix.IoctlSetTermios(0, unix.TCSETSW, &raw) != nil {
		return func() {}
	}
	return func() { _ = unix.IoctlSetTermios(0, unix.TCSETSW, old) }
}

// DrainStdin discards keyboard input until stop closes, so Enter on a focused
// HUD pane cannot scroll or stack status lines.
func DrainStdin(stop <-chan struct{}) {
	buf := make([]byte, 4096)
	for {
		select {
		case <-stop:
			return
		default:
		}
		if !StdinReady(50 * time.Millisecond) {
			continue
		}
		if n, err := unix.Read(0, buf); err != nil || n == 0 {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Filesystem / processes
// ---------------------------------------------------------------------------

// Home is the user's home directory.
func Home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// ExpandUser expands a leading ~.
func ExpandUser(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

// Resolve makes p absolute and follows symlinks as far as the path exists.
func Resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	rest := ""
	for cur := abs; ; {
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// AtomicWrite replaces path via a per-process temp file beside it, creating the
// parent directory as needed.
func AtomicWrite(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", strings.TrimSuffix(path, filepath.Ext(path)), os.Getpid())
	if err := os.WriteFile(tmp, data, 0o666); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Output runs a command and returns its stdout; ok is false on failure.
func Output(timeout time.Duration, env []string, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	return string(out), true
}

// PidAlive reports whether pid exists and can be signalled by us.
func PidAlive(pid int) bool {
	return pid > 0 && unix.Kill(pid, 0) == nil
}

// ProcRoot is /proc. AGENT_STATUSLINE_PROC repoints it so the golden tests do not
// see whatever harness happens to be running on the machine.
func ProcRoot() string {
	if root := os.Getenv("AGENT_STATUSLINE_PROC"); root != "" {
		return root
	}
	return "/proc"
}

// ProcFiles visits every process with the raw contents of one of its /proc files.
func ProcFiles(name string, visit func(pid int, data []byte)) {
	root := ProcRoot()
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, ent := range ents {
		pid, err := strconv.Atoi(ent.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, ent.Name(), name))
		if err != nil || len(raw) == 0 {
			continue
		}
		visit(pid, raw)
	}
}

// Basename is the last path component of p after trailing slashes; "" for "/".
func Basename(p string) string {
	p = strings.TrimRight(p, "/")
	return p[strings.LastIndexByte(p, '/')+1:]
}

// ShutilCols is $COLUMNS when positive, then stdout's size, then 80. The
// standalone AGY renderer has always sized itself this way.
func ShutilCols() int {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("COLUMNS"))); err == nil && n > 0 {
		return n
	}
	if _, cols := Winsize(1); cols > 0 {
		return cols
	}
	return 80
}
