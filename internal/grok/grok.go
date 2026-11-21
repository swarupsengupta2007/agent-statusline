// Package grok renders the Grok Build HUD from the session files under $GROK_HOME.
//
// Session cost comes from Grok Build's turn_completed updates (usage.costUsdTicks
// and token counters). Those are per-turn; they are summed for the session. Weekly
// and monthly $ are summed the same way across local sessions, clipped to the
// billing windows from the credits API, which itself only gives weekly % and
// monthly credits, not dollars.
package grok

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/swarupsengupta2007/configs/platform/statusline/internal/hud"
)

const (
	defaultRefreshMS = 1000
	defaultWarn      = 70
	defaultCrit      = 90
	billingTTLMS     = 60_000.0
	staleBillingMS   = 300_000.0
	cacheVersion     = 5 // v5: entries may carry period windows with no percent (metric=no_allowance)
	userAgent        = "owned-grok-statusline/1.2"
	// Headless docs: 1 USD = 10^10 ticks (total_cost_usd_ticks).
	usdTicksPerDollar = 10_000_000_000
	// Recompute local week/month $ spend at most this often (full sessions scan).
	periodCostTTL = 60.0
	version       = "grok-statusline 1.4.0"
)

var (
	creditsURL = "https://cli-chat-proxy.grok.com/v1/billing?format=credits"
	monthlyURL = "https://cli-chat-proxy.grok.com/v1/billing"
)

// Grok Build theme backgrounds, sampled against the live TUI (GrokNight body is
// #141414, not the near-black #0a0a0a HTML shell colour).
var (
	grokNightBG      = [3]int{0x14, 0x14, 0x14}
	grokDayBG        = [3]int{0xFA, 0xFA, 0xFA}
	tokyoNightBG     = [3]int{0x1A, 0x1B, 0x26}
	rosePineMoonBG   = [3]int{0x23, 0x21, 0x36}
	oscuraMidnightBG = [3]int{0x03, 0x03, 0x04}
)

// Active paint state: truecolor bg SGR re-applied after every colored span.
var (
	bgSGR  = ""
	sgrEnd = hud.SoftSpanEnd
)

func useColor(enabled, stdoutTTY bool) bool {
	if !enabled {
		return false
	}
	// HUD panes always want color. Respect NO_COLOR only for shell dumps when the
	// caller is not a watch strip (FORCE_COLOR / isatty still win).
	if os.Getenv("NO_COLOR") != "" && os.Getenv("FORCE_COLOR") != "1" &&
		!stdoutTTY && os.Getenv("GROK_HUD_FORCE_COLOR") != "1" {
		return false
	}
	return true
}

func c(text, code string, on bool) string {
	if !on || text == "" {
		return text
	}
	return code + bgSGR + text + sgrEnd
}

func parseHexRGB(value string) *[3]int {
	s := strings.TrimLeft(strings.TrimSpace(value), "#")
	if len(s) != 6 {
		return nil
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return nil
	}
	return &[3]int{int(v >> 16), int(v >> 8 & 0xff), int(v & 0xff)}
}

// systemPrefersLight is best-effort dark/light detection for theme=auto.
func systemPrefersLight() bool {
	if out, ok := hud.Output(time.Second, nil, "gsettings", "get", "org.gnome.desktop.interface", "color-scheme"); ok {
		return strings.Contains(out, "prefer-light")
	}
	// KDE Plasma: ColorScheme contains "Light" in common light themes
	if raw, err := os.ReadFile(filepath.Join(hud.Home(), ".config/kdeglobals")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if rest, ok := strings.CutPrefix(line, "ColorScheme="); ok {
				name := strings.ToLower(rest)
				if strings.Contains(name, "light") {
					return true
				}
				if strings.Contains(name, "dark") {
					return false
				}
			}
		}
	}
	// COLORFGBG=fg;bg: a high bg index usually means a light terminal palette
	if cfg := os.Getenv("COLORFGBG"); strings.Contains(cfg, ";") {
		if bg, err := strconv.Atoi(cfg[strings.LastIndexByte(cfg, ';')+1:]); err == nil {
			return bg >= 7
		}
	}
	return false
}

func configThemeName(grokHome string) string {
	raw, err := os.ReadFile(filepath.Join(grokHome, "config.toml"))
	if err != nil {
		return "auto"
	}
	// Last matching bare assignment wins (user overrides above comments).
	name := "auto"
	for _, line := range strings.Split(string(raw), "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "#") || !strings.Contains(s, "=") {
			continue
		}
		key, val, _ := strings.Cut(s, "=")
		if strings.TrimSpace(key) != "theme" {
			continue
		}
		val, _, _ = strings.Cut(val, "#")
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if val != "" {
			name = strings.ToLower(val)
		}
	}
	return name
}

// resolveBG is the RGB for the HUD strip bg, matching the active theme's base.
func resolveBG(grokHome string, color bool) *[3]int {
	if !color {
		return nil
	}
	raw := strings.TrimSpace(os.Getenv("GROK_HUD_BG"))
	switch strings.ToLower(raw) {
	case "none", "off", "0", "default":
		return nil
	}
	if raw != "" {
		if parsed := parseHexRGB(raw); parsed != nil {
			return parsed
		}
	}
	bg := grokNightBG // groknight / grok-night / dark / anything else
	switch configThemeName(grokHome) {
	case "grokday", "grok-day", "light", "day":
		bg = grokDayBG
	case "tokyonight", "tokyo-night", "tokyo":
		bg = tokyoNightBG
	case "rosepine", "rose-pine", "rosepine-moon", "rose-pine-moon":
		bg = rosePineMoonBG
	case "oscura", "oscura-midnight":
		bg = oscuraMidnightBG
	case "auto", "system":
		if systemPrefersLight() {
			bg = grokDayBG
		}
	}
	return &bg
}

// setPaintBG makes span ends keep the line background: soft-clear span attrs then
// re-assert bg, never a full reset, so there are no terminal-default holes.
func setPaintBG(bg *[3]int) string {
	if bg == nil {
		bgSGR, sgrEnd = "", hud.SoftSpanEnd
		return ""
	}
	bgSGR = fmt.Sprintf("\x1b[48;2;%d;%d;%dm", bg[0], bg[1], bg[2])
	sgrEnd = hud.SoftSpanEnd + bgSGR
	return bgSGR
}

// paintFrame fits each line to the terminal width and pads it under truecolor bg.
//
// Lines longer than the pane must be clipped: otherwise the terminal wraps and
// watch mode stacks duplicate identity lines.
//
// When rows is set (herdr floors at about 5 for 3 content lines), bottomAlign puts
// the status at the screen bottom with leftover rows above it; otherwise it sits at
// the top with the leftover rows as a margin below.
func paintFrame(text, sgr string, cols, rows int, bottomAlign bool) string {
	width := 80
	if cols > 0 {
		width = max(1, cols)
	}
	var styled []string
	for _, line := range strings.Split(text, "\n") {
		line = hud.ClipANSI(line, width, "")
		pad := hud.Repeat(" ", width-hud.VisibleLen(line))
		if sgr != "" {
			styled = append(styled, sgr+line+sgr+pad)
		} else {
			styled = append(styled, line+pad)
		}
	}
	if rows <= 0 {
		return strings.Join(styled, "\n")
	}
	paneRows := max(1, rows)
	if len(styled) > paneRows {
		styled = styled[:paneRows]
	}
	blank := sgr + hud.Repeat(" ", width)
	cells := make([]string, 0, paneRows)
	fillers := paneRows - len(styled)
	if bottomAlign {
		for i := 0; i < fillers; i++ {
			cells = append(cells, blank)
		}
	}
	cells = append(cells, styled...)
	if !bottomAlign {
		for i := 0; i < fillers; i++ {
			cells = append(cells, blank)
		}
	}
	// Absolute CUP per row: bottom-flush even when herdr floors the pane at 6+. Set
	// the theme bg *before* EL so erase fills with Grok chrome, not terminal black.
	var b strings.Builder
	b.WriteString("\x1b[?25l")
	for i, cell := range cells {
		fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[2K%s", i+1, sgr, cell)
	}
	fmt.Fprintf(&b, "\x1b[%d;%dH", paneRows, width)
	return b.String()
}

func colorByPct(text string, pct float64, warn, crit int, on bool) string {
	switch {
	case pct >= float64(crit):
		return c(text, hud.Red, on)
	case pct >= float64(warn):
		return c(text, hud.Yellow, on)
	}
	return c(text, hud.Green, on)
}

// bar uses a filled track in warn/crit colour and a dim empty track, so it sits on
// the chrome instead of reading as a solid slab (0%) or a pure-black hole.
func bar(pct float64, width, warn, crit int, on bool) string {
	pct = math.Max(0, math.Min(100, pct))
	filled := max(0, min(width, hud.Round(pct/100.0*float64(width))))
	fill := ""
	if filled > 0 {
		fill = colorByPct(hud.Repeat("█", filled), pct, warn, crit, on)
	}
	return fill + c(hud.Repeat("░", width-filled), hud.Dim, on)
}

// ---------------------------------------------------------------------------
// Formatting
// ---------------------------------------------------------------------------

func formatUSD(usd float64) string {
	switch {
	case math.IsNaN(usd) || usd <= 0:
		return "$0"
	case usd < 0.01:
		return fmt.Sprintf("$%.4f", usd)
	case usd < 1:
		return fmt.Sprintf("$%.3f", usd)
	case usd < 100:
		return fmt.Sprintf("$%.2f", usd)
	}
	return fmt.Sprintf("$%.0f", usd)
}

func formatDuration(seconds float64) string {
	if seconds < 0 || math.IsNaN(seconds) {
		return ""
	}
	s := int64(seconds)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	mins := s / 60
	if mins < 60 {
		return fmt.Sprintf("%dm", mins)
	}
	if rem := mins % 60; rem != 0 {
		return fmt.Sprintf("%dh %dm", mins/60, rem)
	}
	return fmt.Sprintf("%dh", mins/60)
}

func shortModel(id string) string {
	if id == "" {
		return "Grok"
	}
	if rest, ok := strings.CutPrefix(id, "grok-"); ok {
		return "Grok " + rest
	}
	return id
}

func projectPath(cwd string) string {
	if cwd == "" {
		return "."
	}
	segs := strings.FieldsFunc(cwd, func(r rune) bool { return r == '/' || r == '\\' })
	if len(segs) == 0 {
		return "/"
	}
	return segs[len(segs)-1]
}

func parseISO(s string) (float64, bool) {
	return hud.ParseISO(s, time.Local)
}

func formatResetCountdown(periodEnd any, nowMS float64) string {
	s, _ := periodEnd.(string)
	if s == "" {
		return ""
	}
	endSec, ok := parseISO(s)
	if !ok {
		return ""
	}
	ms := endSec*1000 - nowMS
	if ms <= 0 {
		return "soon"
	}
	totalMin := int64(ms / 60_000)
	days := totalMin / (24 * 60)
	hours := totalMin % (24 * 60) / 60
	minutes := totalMin % 60
	switch {
	case days > 0:
		if hours > 0 {
			return fmt.Sprintf("%dd%dh", days, hours)
		}
		return fmt.Sprintf("%dd", days)
	case hours > 0:
		if minutes > 0 && hours < 6 {
			return fmt.Sprintf("%dh%dm", hours, minutes)
		}
		return fmt.Sprintf("%dh", max(1, hours))
	}
	return fmt.Sprintf("%dm", max(1, minutes))
}

// quoteSegment percent-encodes everything but unreserved characters.
func quoteSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.IndexByte("_.-~", ch) >= 0 {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

// encodeCwdSegment follows Grok: path segments URL-encoded, joined by %2F, with a
// leading / → %2F.
func encodeCwdSegment(cwd string) string {
	var segs []string
	for _, s := range strings.Split(cwd, "/") {
		if s != "" {
			segs = append(segs, quoteSegment(s))
		}
	}
	enc := strings.Join(segs, "%2F")
	if strings.HasPrefix(cwd, "/") {
		return "%2F" + enc
	}
	return enc
}

// ---------------------------------------------------------------------------
// Processes
// ---------------------------------------------------------------------------

func isDescendant(pid, ancestor int) bool {
	current := pid
	for i := 0; i < 40; i++ {
		if current == ancestor {
			return true
		}
		raw, err := os.ReadFile(filepath.Join(hud.ProcRoot(), strconv.Itoa(current), "stat"))
		if err != nil {
			return false
		}
		stat := string(raw)
		closeParen := strings.Index(stat, ")")
		if closeParen < 0 || closeParen+2 > len(stat) {
			return false
		}
		rest := strings.Fields(stat[closeParen+2:])
		if len(rest) < 2 {
			return false
		}
		ppid, err := strconv.Atoi(rest[1])
		if err != nil || ppid <= 1 {
			return false
		}
		current = ppid
	}
	return false
}

var grokCmdRE = regexp.MustCompile(`(^|/)grok[\x00 ]`)

func listLiveGrokPids() []int {
	var out []int
	hud.ProcFiles("cmdline", func(pid int, raw []byte) {
		cmd := string(raw)
		if !strings.Contains(cmd, "grok") {
			return
		}
		for _, skip := range []string{"grok-hud", "grok-tmux", "statusline", "grok-with-hud", "grok-herdr"} {
			if strings.Contains(cmd, skip) {
				return
			}
		}
		if strings.Contains(cmd, "/.grok/bin/grok") || strings.Contains(cmd, "/bin/grok") || grokCmdRE.MatchString(cmd) {
			out = append(out, pid)
		}
	})
	return out
}

func tmuxPanePids() []int {
	if os.Getenv("TMUX") == "" {
		return nil
	}
	raw, ok := hud.Output(400*time.Millisecond, nil, "tmux", "list-panes", "-F", "#{pane_pid}")
	if !ok {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(raw) {
		if n, err := strconv.Atoi(f); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// herdrTabShellPids finds shell PIDs for panes sharing this HUD's herdr tab.
func herdrTabShellPids() []int {
	if os.Getenv("HERDR_ENV") == "" {
		return nil
	}
	tabID, selfPane := os.Getenv("HERDR_TAB_ID"), os.Getenv("HERDR_PANE_ID")
	if tabID == "" {
		return nil
	}
	raw, ok := hud.Output(600*time.Millisecond, nil, "herdr", "pane", "list")
	if !ok {
		return nil
	}
	var siblings []map[string]any
	for _, item := range hud.List(hud.Obj(hud.ParseObject([]byte(raw))["result"])["panes"]) {
		if p, ok := item.(map[string]any); ok && p["tab_id"] == tabID {
			siblings = append(siblings, p)
		}
	}
	var pids []int
	for _, p := range siblings {
		pane := hud.Str(p["pane_id"])
		// Skip our own HUD pane when a sibling Grok pane exists.
		if selfPane != "" && pane == selfPane && len(siblings) > 1 {
			continue
		}
		info, ok := hud.Output(500*time.Millisecond, nil, "herdr", "pane", "process-info", "--pane", pane)
		if !ok {
			continue
		}
		pi := hud.Obj(hud.Obj(hud.ParseObject([]byte(info))["result"])["process_info"])
		if shell := hud.I(pi["shell_pid"]); shell > 0 {
			pids = append(pids, int(shell))
		}
		for _, fp := range hud.List(pi["foreground_processes"]) {
			if pid, ok := hud.Num(hud.Obj(fp)["pid"]); ok {
				pids = append(pids, int(pid))
			}
		}
	}
	return pids
}

func windowGrokPids(candidates []int) map[int]bool {
	panes := tmuxPanePids()
	if len(panes) == 0 {
		panes = herdrTabShellPids()
	}
	out := map[int]bool{}
	if len(panes) == 0 {
		return out
	}
	for _, pid := range candidates {
		for _, pp := range panes {
			if pid == pp || isDescendant(pid, pp) {
				out[pid] = true
				break
			}
		}
	}
	return out
}

func pickSIDFromLogs(grokHome string, pid int) string {
	data, ok := hud.ReadTail(filepath.Join(grokHome, "logs", "unified.jsonl"), 512*1024)
	if !ok {
		return ""
	}
	pidA, pidB := fmt.Sprintf(`"pid":%d`, pid), fmt.Sprintf(`"pid": %d`, pid)
	last := ""
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, pidA) && !strings.Contains(line, pidB) {
			continue
		}
		o := hud.ParseObject([]byte(line))
		if hud.I(o["pid"]) == int64(pid) && hud.Truthy(o["sid"]) {
			last = hud.Str(o["sid"])
		}
	}
	return last
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func findSessionDir(grokHome, sessionID, cwd string) string {
	if cwd != "" {
		if d := filepath.Join(grokHome, "sessions", encodeCwdSegment(cwd), sessionID); isDir(d) {
			return d
		}
	}
	root := filepath.Join(grokHome, "sessions")
	ents, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), ".") || ent.Name() == "session_search.sqlite" {
			continue
		}
		if cand := filepath.Join(root, ent.Name(), sessionID); isDir(cand) {
			return cand
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Live context from updates (compact-aware)
// ---------------------------------------------------------------------------

// readLiveContext returns (latest tokens, tokens after compact, saw compact).
func readLiveContext(updates string) (int64, int64, bool) {
	data, ok := hud.ReadTail(updates, 256*1024)
	if !ok {
		return 0, 0, false
	}
	var latest, afterCompact int64
	saw := false
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || !strings.Contains(line, "totalTokens") && !strings.Contains(line, "compact") {
			continue
		}
		var o map[string]any
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		params := hud.Obj(o["params"])
		update := hud.Obj(params["update"])
		if su := hud.Str(update["sessionUpdate"]); strings.HasSuffix(su, "compact_completed") {
			saw = true
			if after, ok := hud.Num(hud.Or(update["tokens_after"], update["tokensAfter"])); ok && after > 0 {
				afterCompact = int64(after)
				latest = afterCompact
			}
		}
		if n, ok := hud.Num(hud.Obj(params["_meta"])["totalTokens"]); ok && n > 0 {
			latest = int64(n)
		}
	}
	return latest, afterCompact, saw
}

// ---------------------------------------------------------------------------
// Session spend (per-turn usage on turn_completed → session totals)
// ---------------------------------------------------------------------------

type sessionSpend struct {
	costUSDTicks, inputTokens, outputTokens, totalTokens int64
	cachedReadTokens, reasoningTokens, modelCalls        int64
	turnsWithUsage, turnsWithCost                        int64
	costPartial                                          bool // saw usage turns missing costUsdTicks
}

func (s sessionSpend) costUSD() (float64, bool) {
	if s.turnsWithCost <= 0 {
		return 0, false
	}
	return float64(s.costUSDTicks) / usdTicksPerDollar, true
}

func (s sessionSpend) asMap() map[string]any {
	d := map[string]any{
		"inputTokens": s.inputTokens, "outputTokens": s.outputTokens, "totalTokens": s.totalTokens,
		"cachedReadTokens": s.cachedReadTokens, "reasoningTokens": s.reasoningTokens,
		"modelCalls": s.modelCalls, "turnsWithUsage": s.turnsWithUsage, "turnsWithCost": s.turnsWithCost,
		"costPartial": s.costPartial,
	}
	if usd, ok := s.costUSD(); ok {
		d["costUsd"] = usd
		d["costUsdTicks"] = s.costUSDTicks
	}
	return d
}

func (s *sessionSpend) add(usage map[string]any) {
	s.turnsWithUsage++
	pos := func(key string) int64 { return max(0, hud.I(usage[key])) }
	s.inputTokens += pos("inputTokens")
	s.outputTokens += pos("outputTokens")
	s.totalTokens += pos("totalTokens")
	s.cachedReadTokens += pos("cachedReadTokens")
	s.reasoningTokens += pos("reasoningTokens")
	s.modelCalls += pos("modelCalls")
	if ticks, ok := hud.Num(usage["costUsdTicks"]); ok && ticks >= 0 {
		s.costUSDTicks += int64(ticks)
		s.turnsWithCost++
	} else {
		s.costPartial = true // usage present but cost not stamped (some auth paths)
	}
}

type spendEntry struct {
	offset int64
	spend  sessionSpend
}

// path -> scan position for incremental --watch rescans
var spendCache = map[string]spendEntry{}

var (
	needleCostTicks     = []byte("costUsdTicks")
	needleTurnCompleted = []byte("turn_completed")
)

// readSessionSpend sums per-turn usage from updates.jsonl. Grok writes usage on
// each turn_completed update, not as a running total. --watch only scans newly
// appended bytes; a file that shrank is scanned afresh, and an unterminated last
// line is left for the next pass, when it can be read whole.
func readSessionSpend(updates string) sessionSpend {
	fi, err := os.Stat(updates)
	if err != nil {
		delete(spendCache, updates)
		return sessionSpend{}
	}
	entry := spendCache[updates]
	if entry.offset > fi.Size() {
		entry = spendEntry{}
	}
	if entry.offset == fi.Size() {
		return entry.spend
	}
	ok := hud.EachLine(updates, entry.offset, func(raw []byte) bool {
		if raw[len(raw)-1] != '\n' {
			return false
		}
		entry.offset += int64(len(raw))
		// Fast reject: most update lines have neither field.
		if !hud.ContainsAny(raw, needleCostTicks, needleTurnCompleted) {
			return true
		}
		var o map[string]any
		if json.Unmarshal(raw, &o) != nil {
			return true
		}
		update := hud.Obj(hud.Obj(o["params"])["update"])
		if update["sessionUpdate"] != "turn_completed" {
			return true
		}
		if usage, ok := update["usage"].(map[string]any); ok {
			entry.spend.add(usage)
		}
		return true
	})
	if !ok {
		return spendCache[updates].spend
	}
	spendCache[updates] = entry
	return entry.spend
}

func reconcileContext(signals map[string]any, updates string) map[string]any {
	liveLatest, liveAfter, saw := readLiveContext(updates)
	window := hud.I(signals["contextWindowTokens"])
	if window == 0 {
		window = 500_000
	}
	signalUsed := hud.I(signals["contextTokensUsed"])
	used := signalUsed
	if liveLatest > 0 {
		if signalUsed == 0 || saw || float64(liveLatest) < float64(signalUsed)*0.9 || liveLatest > signalUsed {
			used = liveLatest
		}
	} else if liveAfter > 0 && (signalUsed == 0 || liveAfter < signalUsed) {
		used = liveAfter
	}
	if used > 0 {
		out := make(map[string]any, len(signals)+3)
		for k, v := range signals {
			out[k] = v
		}
		out["contextTokensUsed"] = float64(used)
		out["contextWindowTokens"] = float64(window)
		out["contextWindowUsage"] = float64(hud.Round(float64(used) / float64(window) * 100))
		return out
	}
	return signals
}

// ---------------------------------------------------------------------------
// Session collection
// ---------------------------------------------------------------------------

type sessionSnap struct {
	sessionID, cwd, openedAt string
	pid                      int
	live, focused            bool
	summary, signals         map[string]any
	spend                    sessionSpend
}

type activeSession struct {
	sessionID, cwd, openedAt string
	pid                      int
}

func loadActive(grokHome string) []activeSession {
	var out []activeSession
	for _, item := range hud.List(hud.ReadJSON(filepath.Join(grokHome, "active_sessions.json"))) {
		s, ok := item.(map[string]any)
		if !ok || !hud.Truthy(s["session_id"]) {
			continue
		}
		pid := 0
		if f, ok := hud.Num(s["pid"]); ok {
			pid = int(f)
		}
		out = append(out, activeSession{hud.Str(s["session_id"]), hud.Str(s["cwd"]), hud.Str(s["opened_at"]), pid})
	}
	return out
}

func loadSnapshot(grokHome string, a activeSession) *sessionSnap {
	d := findSessionDir(grokHome, a.sessionID, a.cwd)
	if d == "" {
		return nil
	}
	summary := hud.Obj(hud.ReadJSON(filepath.Join(d, "summary.json")))
	signals := hud.Obj(hud.ReadJSON(filepath.Join(d, "signals.json")))
	updates := filepath.Join(d, "updates.jsonl")
	signals = reconcileContext(signals, updates)
	cwd := hud.Str(hud.Or(a.cwd, hud.Obj(summary["info"])["cwd"], summary["git_root_dir"], ""))
	return &sessionSnap{sessionID: a.sessionID, cwd: cwd, openedAt: a.openedAt, pid: a.pid,
		live: hud.PidAlive(a.pid), summary: summary, signals: signals, spend: readSessionSpend(updates)}
}

func inMux() bool {
	return os.Getenv("TMUX") != "" || os.Getenv("HERDR_ENV") != ""
}

func newestChild(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestMT := "", -1.0
	for _, ent := range ents {
		fi, err := os.Stat(filepath.Join(dir, ent.Name()))
		if err != nil || !fi.IsDir() {
			continue
		}
		if mt := hud.Mtime(fi); mt > bestMT {
			best, bestMT = ent.Name(), mt
		}
	}
	return best
}

func isoOr(s, def string) float64 {
	if s == "" {
		s = def
	}
	t, ok := parseISO(s)
	if !ok {
		return 0
	}
	return t
}

func collectSessions(grokHome, cwdFilter, sessionID string, now float64) []*sessionSnap {
	active := loadActive(grokHome)
	var candidates []activeSession

	switch {
	case sessionID != "":
		match := activeSession{sessionID: sessionID, cwd: cwdFilter}
		for _, a := range active {
			if a.sessionID == sessionID {
				match = a
				break
			}
		}
		candidates = append(candidates, match)
	case cwdFilter != "":
		norm := hud.Resolve(cwdFilter)
		for _, a := range active {
			if a.cwd != "" && hud.Resolve(a.cwd) == norm {
				candidates = append(candidates, a)
			}
		}
		// Inside a multiplexer: do not fall back to a stale on-disk session (sticky
		// % flash when the live session is gone).
		if len(candidates) == 0 && !inMux() {
			if best := newestChild(filepath.Join(grokHome, "sessions", encodeCwdSegment(norm))); best != "" {
				candidates = append(candidates, activeSession{sessionID: best, cwd: norm})
			}
		}
	default:
		candidates = append(candidates, active...)
	}

	var activePids []int
	for _, a := range active {
		if hud.PidAlive(a.pid) {
			activePids = append(activePids, a.pid)
		}
	}
	window := windowGrokPids(activePids)
	if len(window) == 0 && inMux() {
		// Broader probe: any live grok descendant of this window/tab's shells.
		window = windowGrokPids(listLiveGrokPids())
	}
	probe := activePids
	if len(window) > 0 {
		probe = probe[:0:0]
		for pid := range window {
			probe = append(probe, pid)
		}
		sort.Ints(probe)
	}

	focused := map[string]bool{}
	for _, pid := range probe {
		sid := pickSIDFromLogs(grokHome, pid)
		if sid == "" {
			continue
		}
		focused[sid] = true
		found := false
		for i := range candidates {
			if candidates[i].sessionID == sid {
				candidates[i].pid = pid
				found = true
			}
		}
		if !found {
			cwd := cwdFilter
			if cwd == "" {
				for _, a := range active {
					if a.pid == pid {
						cwd = a.cwd
						break
					}
				}
			}
			candidates = append(candidates, activeSession{sid, cwd,
				hud.Epoch(now).UTC().Format("2006-01-02T15:04:05.000000-07:00"), pid})
		}
	}

	seen := map[string]bool{}
	var snaps []*sessionSnap
	for _, a := range candidates {
		if seen[a.sessionID] {
			continue
		}
		seen[a.sessionID] = true
		if snap := loadSnapshot(grokHome, a); snap != nil {
			snap.focused = focused[a.sessionID]
			snaps = append(snaps, snap)
		}
	}

	boolF := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	key := func(s *sessionSnap) [5]float64 {
		activeAt := isoOr(hud.Str(hud.Or(s.summary["last_active_at"], s.summary["updated_at"], "")), "1970-01-01")
		return [5]float64{-boolF(s.focused), -boolF(window[s.pid]), -isoOr(s.openedAt, "1970-01-01"), -boolF(s.live), -activeAt}
	}
	sort.SliceStable(snaps, func(i, j int) bool {
		a, b := key(snaps[i]), key(snaps[j])
		for k := range a {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return false
	})
	return snaps
}

// ---------------------------------------------------------------------------
// Billing
// ---------------------------------------------------------------------------

func readAuthToken(grokHome string) string {
	path := filepath.Join(grokHome, "auth.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	auth := hud.ParseObject(raw)
	for _, k := range hud.KeyOrder(raw) {
		entry := hud.Obj(auth[k])
		if tok, ok := hud.Or(entry["key"], entry["access_token"]).(string); ok && len(tok) > 10 {
			return tok
		}
	}
	return ""
}

func cachePath(grokHome string) string {
	primary := filepath.Join(grokHome, "hud", "billing-cache.json")
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	// One-time legacy path from the removed grok-hud plugin
	legacy := filepath.Join(grokHome, "plugins", "grok-hud", "billing-cache.json")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return primary
}

func readBillingCache(grokHome string, ttlMS, now float64) map[string]any {
	data, ok := hud.ReadJSON(cachePath(grokHome)).(map[string]any)
	if !ok || hud.I(data["version"]) != cacheVersion {
		return nil
	}
	fetched, ok := parseISO(hud.Str(data["fetchedAt"]))
	if !ok {
		return nil
	}
	if age := now*1000 - fetched*1000; age < 0 || age > ttlMS {
		return nil
	}
	payload, ok := data["data"].(map[string]any)
	if !ok {
		return nil
	}
	// An allowance-less account publishes no percent, and is still worth caching:
	// its period windows are good, and refetching them on every render is not.
	if _, ok := hud.Num(payload["percent"]); !ok && payload["metric"] != "no_allowance" {
		return nil
	}
	out := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		out[k] = v
	}
	out["source"] = "cache"
	return out
}

func writeBillingCache(grokHome string, usage map[string]any) {
	raw, err := json.MarshalIndent(map[string]any{"version": cacheVersion, "fetchedAt": usage["fetchedAt"], "data": usage}, "", "  ")
	if err != nil {
		return
	}
	// Always the owned path: never recreate the plugin dir.
	_ = hud.AtomicWrite(filepath.Join(grokHome, "hud", "billing-cache.json"), append(raw, '\n'))
}

func billingFailMarker(grokHome string) string {
	return filepath.Join(grokHome, "hud", "billing-failed")
}

// billingBackedOff reports a failed fetch within the TTL. Without this, an expired
// token or a dead endpoint costs up to two HTTP timeouts on every full render.
func billingBackedOff(grokHome string, ttlMS, now float64) bool {
	fi, err := os.Stat(billingFailMarker(grokHome))
	if err != nil {
		return false
	}
	age := (now - hud.Mtime(fi)) * 1000
	return age >= 0 && age < ttlMS
}

func markBillingFailed(grokHome string) {
	p := billingFailMarker(grokHome)
	if os.MkdirAll(filepath.Dir(p), 0o777) == nil {
		_ = os.WriteFile(p, nil, 0o666)
		when := hud.Epoch(hud.Now())
		_ = os.Chtimes(p, when, when)
	}
}

var billingClient = &http.Client{Timeout: 8 * time.Second}

func httpGetJSON(url, token string) any {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("x-grok-client-version", "0.2.93")
	resp, err := billingClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

func numVal(v any) (float64, bool) {
	if f, ok := hud.Num(v); ok {
		return f, true
	}
	if m, ok := v.(map[string]any); ok {
		return hud.Num(m["val"])
	}
	return 0, false
}

func strOrNil(v any) any {
	if s, ok := v.(string); ok {
		return s
	}
	return nil
}

func billingConfig(body any) map[string]any {
	b, ok := body.(map[string]any)
	if !ok {
		return nil
	}
	if cfg, ok := b["config"].(map[string]any); ok {
		return cfg
	}
	return b
}

func clamp100(f float64) float64 {
	return math.Max(0, math.Min(100, f))
}

func parseCredits(body any) map[string]any {
	config := billingConfig(body)
	if config == nil {
		return map[string]any{}
	}
	pu := hud.List(config["productUsage"])
	var first map[string]any
	if len(pu) > 0 {
		first, _ = pu[0].(map[string]any)
	}
	percent, hasPct := hud.Num(config["creditUsagePercent"])
	if !hasPct && first != nil {
		percent, hasPct = hud.Num(first["usagePercent"])
	}
	period := hud.Obj(config["currentPeriod"])
	raw := strings.ToUpper(hud.Str(period["type"]))
	ptype := "unknown"
	if strings.Contains(raw, "WEEK") {
		ptype = "weekly"
	} else if strings.Contains(raw, "MONTH") {
		ptype = "monthly"
	}
	start := hud.Or(period["start"], config["billingPeriodStart"])
	end := hud.Or(period["end"], config["billingPeriodEnd"])
	weekly := func(v any) any {
		if ptype != "monthly" {
			return strOrNil(v)
		}
		return nil
	}
	out := map[string]any{
		"periodType": ptype, "periodStart": strOrNil(start), "periodEnd": strOrNil(end),
		"weekStart": weekly(start), "weekEnd": weekly(end), "product": nil,
	}
	if first != nil {
		out["product"] = strOrNil(first["product"])
	}
	if hasPct {
		out["percent"] = clamp100(percent)
		out["metric"] = "weekly_percent"
	}
	return out
}

func parseMonthly(body any) map[string]any {
	config := billingConfig(body)
	if config == nil {
		return map[string]any{}
	}
	used, ok1 := numVal(config["used"])
	limit, ok2 := numVal(config["monthlyLimit"])
	if !ok1 || !ok2 || limit <= 0 {
		return map[string]any{}
	}
	return map[string]any{
		"percent": clamp100(used / limit * 100), "periodType": "monthly",
		"periodStart": strOrNil(config["billingPeriodStart"]), "periodEnd": strOrNil(config["billingPeriodEnd"]),
		"used": used, "limit": limit, "metric": "monthly_absolute",
	}
}

func mergeBilling(creditsBody, monthlyBody any) map[string]any {
	credits, monthly := parseCredits(creditsBody), parseMonthly(monthlyBody)
	weekStart, weekEnd := credits["weekStart"], credits["weekEnd"]
	monthStart, monthEnd := monthly["periodStart"], monthly["periodEnd"]
	base := func() map[string]any {
		return map[string]any{
			"periodStart": hud.Or(credits["periodStart"], weekStart, monthStart),
			"periodEnd":   hud.Or(credits["periodEnd"], weekEnd, monthEnd),
			"weekStart":   weekStart, "weekEnd": weekEnd, "monthStart": monthStart, "monthEnd": monthEnd,
			"used": monthly["used"], "limit": monthly["limit"], "product": credits["product"],
		}
	}
	if pct, ok := hud.Num(credits["percent"]); ok {
		out := base()
		out["percent"] = pct
		out["metric"] = "weekly_percent"
		out["periodType"] = hud.Or(credits["periodType"], "weekly")
		if credits["periodType"] == "unknown" {
			out["periodType"] = "weekly"
		}
		return out
	}
	if pct, ok := hud.Num(monthly["percent"]); ok {
		out := base()
		out["periodStart"], out["periodEnd"] = monthStart, monthEnd
		out["percent"] = pct
		out["periodType"] = "monthly"
		out["metric"] = "monthly_absolute"
		return out
	}
	// No allowance percentage anywhere. Unified-billing accounts stopped publishing
	// creditUsagePercent / productUsage and report monthlyLimit 0, so both parsers
	// legitimately find no percent. The period windows are still good, and weekly /
	// monthly $ are summed locally and never needed the percent at all.
	if hud.Truthy(weekStart) || hud.Truthy(weekEnd) || hud.Truthy(monthStart) || hud.Truthy(monthEnd) {
		out := base()
		out["metric"] = "no_allowance"
		out["periodType"] = "weekly"
		if pt := hud.Str(credits["periodType"]); pt != "" && pt != "unknown" {
			out["periodType"] = pt
		}
		return out
	}
	return nil
}

func getCreditUsage(grokHome string, now float64) map[string]any {
	if cached := readBillingCache(grokHome, billingTTLMS, now); cached != nil {
		return cached
	}
	token := readAuthToken(grokHome)
	if token == "" {
		return nil
	}
	stale := func() map[string]any { return readBillingCache(grokHome, staleBillingMS, now) }
	if billingBackedOff(grokHome, billingTTLMS, now) {
		return stale()
	}
	creditsBody := httpGetJSON(creditsURL, token)
	monthlyBody := httpGetJSON(monthlyURL, token)
	if creditsBody == nil && monthlyBody == nil {
		markBillingFailed(grokHome)
		return stale()
	}
	merged := mergeBilling(creditsBody, monthlyBody)
	if merged == nil {
		markBillingFailed(grokHome)
		return nil
	}
	_ = os.Remove(billingFailMarker(grokHome))
	merged["fetchedAt"] = hud.Epoch(now).UTC().Format("2006-01-02T15:04:05.000000-07:00")
	merged["source"] = "live"
	writeBillingCache(grokHome, merged)
	return merged
}

// ---------------------------------------------------------------------------
// Period costs (weekly / monthly $) from local session ledgers
// ---------------------------------------------------------------------------

// parseEpoch normalizes timestamps from updates.jsonl and billing ISO strings.
func parseEpoch(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if x > 1e12 { // milliseconds
			return x / 1000.0, true
		}
		if x > 1e9 { // unix seconds (~2001+)
			return x, true
		}
	case string:
		return parseISO(x)
	}
	return 0, false
}

type periodBounds struct{ weekStart, weekEnd, monthStart, monthEnd float64 }

// boundsFromUsage resolves week/month windows from billing fields, falling back
// to the calendar when billing omitted a bound.
func boundsFromUsage(usage map[string]any, now float64) periodBounds {
	t := hud.Epoch(now).UTC()
	b := periodBounds{}
	var ok bool
	if b.weekStart, ok = parseEpoch(hud.Or(usage["weekStart"], usage["periodStart"])); !ok {
		wd := (int(t.Weekday()) + 6) % 7 // Monday 00:00 UTC of the current ISO week
		b.weekStart = float64(time.Date(t.Year(), t.Month(), t.Day()-wd, 0, 0, 0, 0, time.UTC).Unix())
	}
	if b.weekEnd, ok = parseEpoch(hud.Or(usage["weekEnd"], usage["periodEnd"])); !ok {
		b.weekEnd = now + 1.0
	}
	if b.monthStart, ok = parseEpoch(usage["monthStart"]); !ok {
		b.monthStart = float64(time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).Unix())
	}
	if b.monthEnd, ok = parseEpoch(usage["monthEnd"]); !ok {
		b.monthEnd = now + 1.0
	}
	return b
}

type periodCosts struct {
	weeklyTicks, monthlyTicks int64
	weeklyTurns, monthlyTurns int64
}

// sumLocalPeriodCosts sums costUsdTicks from local turn_completed events into
// week/month windows. Dollar totals are rebuilt from this machine's ledgers, so
// they under-count other devices and unstamped turns.
func sumLocalPeriodCosts(grokHome string, b periodBounds) periodCosts {
	var out periodCosts
	earliest := math.Min(b.weekStart, b.monthStart)
	var files []string
	_ = filepath.WalkDir(filepath.Join(grokHome, "sessions"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "updates.jsonl" {
			files = append(files, p)
		}
		return nil
	})
	for _, updates := range files {
		fi, err := os.Stat(updates)
		// Session last write entirely before both windows → skip.
		if err != nil || hud.Mtime(fi) < earliest {
			continue
		}
		hud.EachLine(updates, 0, func(raw []byte) bool {
			if !hud.ContainsAny(raw, needleCostTicks) {
				return true
			}
			var o map[string]any
			if json.Unmarshal(raw, &o) != nil {
				return true
			}
			update := hud.Obj(hud.Obj(o["params"])["update"])
			if update["sessionUpdate"] != "turn_completed" {
				return true
			}
			ticks, ok := hud.Num(hud.Obj(update["usage"])["costUsdTicks"])
			if !ok || ticks < 0 {
				return true
			}
			sec, ok := parseEpoch(o["timestamp"])
			if !ok {
				return true
			}
			if b.weekStart <= sec && sec < b.weekEnd {
				out.weeklyTicks += int64(ticks)
				out.weeklyTurns++
			}
			if b.monthStart <= sec && sec < b.monthEnd {
				out.monthlyTicks += int64(ticks)
				out.monthlyTurns++
			}
			return true
		})
	}
	return out
}

var periodCache hud.PeriodCache[periodCosts]

func attachPeriodCosts(grokHome string, usage map[string]any, now float64) map[string]any {
	if len(usage) == 0 {
		return usage
	}
	b := boundsFromUsage(usage, now)
	key := fmt.Sprintf("%.0f|%.0f|%.0f|%.0f", b.weekStart, b.weekEnd, b.monthStart, b.monthEnd)
	costs := periodCache.Get(key, float64(time.Now().UnixNano())/1e9, periodCostTTL, func() periodCosts {
		return sumLocalPeriodCosts(grokHome, b)
	})
	out := make(map[string]any, len(usage)+7)
	for k, v := range usage {
		out[k] = v
	}
	out["weeklyCostUsd"] = float64(costs.weeklyTicks) / usdTicksPerDollar
	out["monthlyCostUsd"] = float64(costs.monthlyTicks) / usdTicksPerDollar
	out["weeklyCostTurns"] = costs.weeklyTurns
	out["monthlyCostTurns"] = costs.monthlyTurns
	out["periodCostSource"] = "local_sessions"
	// Keep bounds for JSON consumers / debugging.
	out["weekStartEpoch"] = b.weekStart
	out["monthStartEpoch"] = b.monthStart
	return out
}

// ---------------------------------------------------------------------------
// Render
// ---------------------------------------------------------------------------

func renderIdentity(s *sessionSnap, color bool, effort string) string {
	modelID := hud.Str(hud.Or(s.signals["primaryModelId"], s.summary["current_model_id"], "grok"))
	head := c("["+shortModel(modelID)+"]", hud.Cyan, color)
	// TUI stdin effort.level is live; summary.json lags an in-session switch.
	if effort == "" {
		effort = hud.Str(s.summary["reasoning_effort"])
	}
	if effort != "" {
		head += " " + c(effort, hud.Magenta, color)
	}
	parts := []string{head}
	if s.cwd != "" {
		parts = append(parts, c(projectPath(s.cwd), hud.Yellow, color))
	}
	if title := hud.Or(s.summary["generated_title"], s.summary["session_summary"]); hud.Truthy(title) {
		t := hud.Str(title)
		if len([]rune(t)) > 32 {
			t = hud.Runes(t, 29) + "…"
		}
		parts = append(parts, c(t, hud.Dim, color))
	}
	if s.live {
		parts = append(parts, c("● live", hud.Green, color))
	} else {
		parts = append(parts, c("○ stale", hud.Dim, color))
	}
	return strings.Join(parts, " │ ")
}

func renderContext(s *sessionSnap, color bool, warn, crit int, now float64) string {
	sig := s.signals
	used, total := hud.F(sig["contextTokensUsed"]), hud.F(sig["contextWindowTokens"])
	pct, ok := hud.Num(sig["contextWindowUsage"])
	if !ok {
		pct = 0
		if total > 0 {
			pct = float64(hud.Round(used / total * 100))
		}
	}
	value := fmt.Sprintf("%d%%", hud.Round(pct))
	if total > 0 {
		value += " (" + hud.FormatTokens(used) + "/" + hud.FormatTokens(total) + ")"
	}
	parts := []string{c("Context", hud.Dim, color) + " " + bar(pct, 10, warn, crit, color) + " " + colorByPct(value, pct, warn, crit, color)}
	// Session spend, right after Context as on Claude's line, so a narrow pane clips
	// Turns / Tools first.
	if spend := renderSessionSpend(s.spend, color); spend != "" {
		parts = append(parts, spend)
	}
	dur := ""
	if secs, ok := hud.Num(sig["sessionDurationSeconds"]); ok {
		dur = formatDuration(secs)
	}
	if dur == "" && s.openedAt != "" {
		if opened, ok := parseISO(s.openedAt); ok {
			dur = formatDuration(now - opened)
		}
	}
	if dur != "" {
		parts = append(parts, c("Time", hud.Dim, color)+" "+c(dur, hud.Dim, color))
	}
	if sig["turnCount"] != nil {
		parts = append(parts, c("Turns", hud.Dim, color)+" "+c(hud.Str(sig["turnCount"]), hud.Dim, color))
	}
	if sig["toolCallCount"] != nil {
		parts = append(parts, c("Tools", hud.Dim, color)+" "+c(hud.Str(sig["toolCallCount"]), hud.Dim, color))
	}
	if pct >= float64(crit) {
		parts = append(parts, c("⚠ context critical", hud.Red, color))
	} else if pct >= float64(warn) {
		parts = append(parts, c("⚠ context high", hud.Yellow, color))
	}
	return strings.Join(parts, " │ ")
}

// renderSessionSpend is "Cost $0.117 · Σ 172k": dollars when costUsdTicks was
// stamped, Σ tokens whenever any turn reported usage.
func renderSessionSpend(s sessionSpend, color bool) string {
	if s.turnsWithUsage <= 0 {
		return ""
	}
	var bits []string
	if usd, ok := s.costUSD(); ok {
		label := formatUSD(usd)
		if s.costPartial {
			// Some turns lacked cost: mark incomplete so we never look "free".
			label = "~" + label
		}
		bits = append(bits, c("Cost", hud.Dim, color)+" "+c(label, hud.Magenta, color))
	}
	// Σ = sum of per-turn totalTokens (billable volume), not context window size.
	if s.totalTokens > 0 {
		bits = append(bits, c("Σ", hud.Dim, color)+" "+c(hud.FormatTokens(float64(s.totalTokens)), hud.Dim, color))
	} else if s.inputTokens != 0 || s.outputTokens != 0 {
		bits = append(bits, c("Σ", hud.Dim, color)+" "+c(hud.FormatTokens(float64(s.inputTokens+s.outputTokens)), hud.Dim, color))
	}
	return strings.Join(bits, " · ")
}

// renderPeriodCosts is "· cost weekly $1.40 · monthly $12.30" for the usage line.
func renderPeriodCosts(usage map[string]any, color bool) string {
	var bits []string
	if w := hud.F(usage["weeklyCostUsd"]); w > 0 {
		bits = append(bits, "weekly "+formatUSD(w))
	}
	if m := hud.F(usage["monthlyCostUsd"]); m > 0 {
		bits = append(bits, "monthly "+formatUSD(m))
	}
	if len(bits) == 0 {
		return ""
	}
	return c(" · cost ", hud.Dim, color) + c(strings.Join(bits, " · "), hud.Magenta, color)
}

func renderUsage(usage map[string]any, color bool, warn, crit int, nowMS float64) string {
	if len(usage) == 0 {
		return ""
	}
	reset := formatResetCountdown(usage["periodEnd"], nowMS)
	pct, ok := hud.Num(usage["percent"])
	if !ok {
		// No allowance percentage published (see mergeBilling). The reset countdown
		// and the locally-summed period $ are still real, so render those rather
		// than dropping the row and leaving the HUD a blank line.
		costs := renderPeriodCosts(usage, color)
		if costs == "" && reset == "" {
			return ""
		}
		resetPart := ""
		if reset != "" {
			resetPart = c(" · resets "+reset, hud.Dim, color)
		}
		return c("Usage", hud.Dim, color) + " " + c("n/a", hud.Dim, color) + resetPart + costs
	}
	if pct >= 100 {
		resetPart := ""
		if reset != "" {
			resetPart = " (resets " + reset + ")"
		}
		// Still show period $ costs when the allowance bar is maxed out.
		return c("Usage", hud.Dim, color) + " " + c("⚠ limit reached"+resetPart, hud.Red, color) + renderPeriodCosts(usage, color)
	}
	metric := usage["metric"]
	used, okUsed := hud.Num(usage["used"])
	limit, okLimit := hud.Num(usage["limit"])
	haveCredits := okUsed && okLimit && limit > 0
	value := fmt.Sprintf("%d%%", hud.Round(pct))
	if metric == "monthly_absolute" && haveCredits {
		value += " (" + hud.FormatTokens(used) + "/" + hud.FormatTokens(limit) + ")"
	}
	period := ""
	if usage["periodType"] == "weekly" || metric == "weekly_percent" {
		period = "weekly"
	} else if usage["periodType"] == "monthly" {
		period = "monthly"
	}
	periodPart := ""
	if period != "" {
		periodPart = c(" ("+period+")", hud.Dim, color)
	}
	resetPart := ""
	if reset != "" {
		resetPart = c(" · resets "+reset, hud.Dim, color)
	}
	monthlyPart := ""
	if metric == "weekly_percent" && haveCredits {
		monthlyPart = c(fmt.Sprintf(" · monthly %d%% (%s/%s)", hud.Round(used/limit*100), hud.FormatTokens(used), hud.FormatTokens(limit)), hud.Dim, color)
	}
	return c("Usage", hud.Dim, color) + " " + bar(pct, 10, warn, crit, color) + " " + colorByPct(value, pct, warn, crit, color) +
		periodPart + resetPart + monthlyPart + renderPeriodCosts(usage, color)
}

func renderText(s *sessionSnap, usage map[string]any, color bool, effort string, now float64) string {
	if s == nil {
		return c("no active Grok session", hud.Dim, color)
	}
	lines := []string{renderIdentity(s, color, effort), renderContext(s, color, defaultWarn, defaultCrit, now)}
	if line := renderUsage(usage, color, defaultWarn, defaultCrit, now*1000); line != "" {
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func renderJSON(s *sessionSnap, usage map[string]any, now float64) string {
	sessions := []any{}
	if s != nil {
		sig := s.signals
		var pid any
		if s.pid != 0 {
			pid = s.pid
		}
		sessions = append(sessions, map[string]any{
			"sessionId": s.sessionID, "cwd": s.cwd, "live": s.live, "pid": pid,
			"model":           hud.Or(sig["primaryModelId"], s.summary["current_model_id"]),
			"reasoningEffort": s.summary["reasoning_effort"],
			"title":           hud.Or(s.summary["generated_title"], s.summary["session_summary"]),
			"context":         map[string]any{"percent": sig["contextWindowUsage"], "used": sig["contextTokensUsed"], "total": sig["contextWindowTokens"]},
			"turns":           sig["turnCount"], "toolCallCount": sig["toolCallCount"],
			"durationSeconds": sig["sessionDurationSeconds"], "spend": s.spend.asMap(),
		})
	}
	var credit any
	if usage != nil {
		credit = usage
	}
	raw, _ := json.MarshalIndent(map[string]any{
		"generatedAt": hud.Epoch(now).UTC().Format("2006-01-02T15:04:05.000000-07:00"),
		"creditUsage": credit, "sessions": sessions,
	}, "", "  ")
	return string(raw)
}

// ---------------------------------------------------------------------------
// Watch / CLI
// ---------------------------------------------------------------------------

func buildOnce(grokHome, cwd, session string, noUsage bool, now float64) (*sessionSnap, map[string]any) {
	var snap *sessionSnap
	if snaps := collectSessions(grokHome, cwd, session, now); len(snaps) > 0 {
		snap = snaps[0]
	}
	var usage map[string]any
	if !noUsage {
		usage = getCreditUsage(grokHome, now)
	}
	return snap, attachPeriodCosts(grokHome, usage, now)
}

// tui is what Grok's status row runs on every refresh. State runs keep live
// identity + context and reuse the cached usage line: its billing and period $
// are only worth recomputing on the refresh_interval trigger.
func tui(grokHome string, frame func(cwd, session, effort string, noUsage bool) string) int {
	raw, _ := io.ReadAll(os.Stdin)
	d := hud.ParseObject(raw)
	clean := func(v any) string { return strings.ReplaceAll(hud.Str(v), "\n", "") }
	session := clean(hud.Or(d["session_id"], ""))
	cwd := clean(hud.Or(hud.Obj(d["workspace"])["current_dir"], d["cwd"], ""))
	trigger := clean(hud.Or(d["trigger"], "state"))
	effort := clean(hud.Obj(d["effort"])["level"])
	if cwd != "" {
		cwd = hud.Resolve(cwd)
	}
	cache := filepath.Join(grokHome, "hud", "tui-usage.line")
	_, cacheErr := os.Stat(cache)

	if trigger == "refresh_interval" || cacheErr != nil {
		lines := hud.TakeLines(frame(cwd, session, effort, false))
		fmt.Println(strings.Join(lines, "\n"))
		if len(lines) >= 3 {
			_ = os.MkdirAll(filepath.Dir(cache), 0o777)
			_ = os.WriteFile(cache, []byte(lines[2]+"\n"), 0o666)
		}
		return 0
	}
	lines := hud.TakeLines(frame(cwd, session, effort, true))
	for _, line := range lines[:min(2, len(lines))] {
		fmt.Println(line)
	}
	// Only keep the usage row when this session actually rendered the HUD.
	if len(lines) >= 2 {
		if cached, err := os.ReadFile(cache); err == nil {
			_, _ = os.Stdout.Write(cached)
		}
	}
	return 0
}

// Main is `agent-statusline -grok`.
func Main(args []string) int {
	fs := flag.NewFlagSet("agent-statusline -grok", flag.ContinueOnError)
	var watch bool
	fs.BoolVar(&watch, "watch", false, "Live refresh")
	fs.BoolVar(&watch, "w", false, "Live refresh")
	fs.Bool("once", false, "Print once (default)")
	tuiMode := fs.Bool("tui", false, "Grok's status row: payload on stdin, cached usage line")
	asJSON := fs.Bool("json", false, "JSON output")
	cwdFlag := fs.String("cwd", "", "Focus sessions for this working directory")
	session := fs.String("session", "", "Focus this session id")
	effort := fs.String("effort", "", "Reasoning effort (TUI stdin effort.level)")
	homeFlag := fs.String("grok-home", "", "Grok home (default: $GROK_HOME or ~/.grok)")
	var intervalMS int
	fs.IntVar(&intervalMS, "interval", 0, "Watch interval ms")
	fs.IntVar(&intervalMS, "n", 0, "Watch interval ms")
	noColor := fs.Bool("no-color", false, "Disable ANSI colors")
	noUsage := fs.Bool("no-usage", false, "Skip billing API")
	showVersion := fs.Bool("version", false, "Print the version")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Println(version)
		return 0
	}

	grokHome := *homeFlag
	if grokHome == "" {
		grokHome = os.Getenv("GROK_HOME")
	}
	if grokHome == "" {
		grokHome = filepath.Join(hud.Home(), ".grok")
	}
	grokHome = hud.ExpandUser(grokHome)

	if *tuiMode && os.Getenv("GROK_HUD_BG") == "" {
		_ = os.Setenv("GROK_HUD_BG", "none")
	}
	stdoutTTY := hud.IsTTY(1) && !*tuiMode
	color := useColor(!*noColor && !*asJSON, stdoutTTY)
	bg := resolveBG(grokHome, color && !*asJSON)
	sgr := setPaintBG(bg)

	if intervalMS == 0 {
		if intervalMS, _ = strconv.Atoi(os.Getenv("GROK_HUD_INTERVAL_MS")); intervalMS == 0 {
			intervalMS = defaultRefreshMS
		}
	}
	cwd := *cwdFlag
	if cwd != "" {
		cwd = hud.Resolve(cwd)
	}
	// Default: bottom-align (flush with screen bottom). herdr floors at about 5 rows
	// for 3 content lines, so leftover theme-bg pad sits above the status.
	// GROK_HUD_FLUSH_BOTTOM=0 top-aligns under Grok instead.
	flushBottom := true
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GROK_HUD_FLUSH_BOTTOM"))) {
	case "0", "false", "no", "off":
		flushBottom = false
	}

	frame := func(cwd, session, effort string, noUsage bool, paneRows int) string {
		now := hud.Now()
		snap, usage := buildOnce(grokHome, cwd, session, noUsage, now)
		if *asJSON {
			return renderJSON(snap, usage, now)
		}
		return paintFrame(renderText(snap, usage, color, effort, now), sgr, hud.TermCols(), paneRows, flushBottom)
	}

	if *tuiMode {
		return tui(grokHome, func(cwd, session, effort string, noUsage bool) string {
			return frame(cwd, session, effort, noUsage, 0)
		})
	}
	if watch {
		watchLoop(sgr, intervalMS, func(rows int) string { return frame(cwd, *session, *effort, *noUsage, rows) })
		return 0
	}
	text := frame(cwd, *session, *effort, *noUsage, 0)
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	fmt.Print(text)
	return 0
}

func watchLoop(sgr string, intervalMS int, frame func(rows int) string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	restore := hud.Cbreak()
	stopDrain := make(chan struct{})
	drained := make(chan struct{})
	// Alt screen + hide cursor + discard keys (Enter must not stack lines).
	fmt.Print("\x1b[?1049h\x1b[?25l\x1b[?7l")
	if sgr != "" {
		fmt.Print(sgr + "\x1b[2J\x1b[H")
	} else {
		fmt.Print("\x1b[H\x1b[2J")
	}
	go func() {
		hud.DrainStdin(stopDrain)
		close(drained)
	}()
	defer func() {
		close(stopDrain)
		select {
		case <-drained:
		case <-time.After(300 * time.Millisecond):
		}
		restore()
		fmt.Print("\x1b[?7h\x1b[?25h\x1b[?1049l")
	}()
	interval := time.Duration(math.Max(0.2, float64(intervalMS)/1000.0) * float64(time.Second))
	for {
		text := frame(hud.TermRows("GROK_HUD_PANE_ROWS"))
		// paintFrame's bottom-align path embeds CUP sequences; a home + clear-down
		// prefix on it would race and flash.
		if !strings.Contains(text, "\x1b[") || !strings.Contains(text, "1;1H") {
			fmt.Print("\x1b[H" + sgr + "\x1b[J")
		}
		fmt.Print(text)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
