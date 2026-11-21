// Package codex renders the Codex HUD from the local ledgers under $CODEX_HOME:
// sessions/YYYY/MM/DD/rollout-*.jsonl, state_5.sqlite and config.toml.
//
// ChatGPT Plus does not stamp invoice dollars, so every $ figure here is an
// estimate at API rates and is marked ~.
package codex

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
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
	userAgent        = "owned-codex-statusline/1.9"
	// Codex Plus primary window is 5h (300 min); secondary is weekly (10080 min).
	fiveHourMinutes = 300
	weeklyMinutes   = 10080
	// A session with no ledger update older than this is "stale" relative to a
	// live CLI. Fresh Codex sessions often have no rollout until the first turn
	// completes; we must NOT fall back to an older cwd-matching thread (that
	// caused 88% vs Codex's 0%).
	staleSession = 30 * 60.0
	// Rate-limit stamps older than this are account-stale; omit, don't mislead.
	staleRateLimit = 6 * 3600.0
	// Default context window when models_cache is missing.
	defaultContextWindow = 272_000
	// Recompute local week/month $ at most this often (full sessions scan).
	periodCostTTL  = 60.0
	snapshotMaxAge = 12 * 3600.0

	layoutAdditive = "additive"
	layoutFull     = "full"
)

// Prices per 1M tokens (input, cached input, output), in match order. Plus/Codex
// subscription is NOT billed this way.
var apiPrices = []struct {
	key            string
	in, cache, out float64
}{
	{"gpt-5.6-sol", 5.00, 0.50, 30.00},
	{"gpt-5.6-terra", 2.50, 0.25, 15.00},
	{"gpt-5.6-luna", 1.00, 0.10, 6.00},
	{"gpt-5.5", 5.00, 0.50, 30.00},
	{"gpt-5.4", 2.50, 0.25, 15.00},
	{"gpt-5.1", 2.50, 0.25, 15.00},
	{"gpt-5", 1.25, 0.125, 10.00},
	{"o3", 2.00, 0.50, 8.00},
	{"o4-mini", 1.10, 0.275, 4.40},
}

// Thin status bar bg: the elevated gray bar Codex uses for chrome, sampled from
// live screenshots. Override with CODEX_HUD_BG=#rrggbb or none.
var defaultBG = [3]int{0x2A, 0x2A, 0x2A}

var (
	bgSGR  = ""
	sgrEnd = hud.SoftSpanEnd
)

func envBool(name string) bool { return os.Getenv(name) != "" }

func useColor(enabled bool) bool {
	if !enabled {
		return false
	}
	if envBool("NO_COLOR") && os.Getenv("FORCE_COLOR") != "1" &&
		!hud.IsTTY(1) && os.Getenv("CODEX_HUD_FORCE_COLOR") != "1" {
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

func sgrFor(bg *[3]int) string {
	if bg == nil {
		return ""
	}
	return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", bg[0], bg[1], bg[2])
}

func resolveBG() *[3]int {
	raw := strings.TrimSpace(os.Getenv("CODEX_HUD_BG"))
	switch strings.ToLower(raw) {
	case "none", "off", "0", "false":
		return nil
	}
	if s := strings.TrimLeft(raw, "#"); len(s) == 6 {
		if v, err := strconv.ParseUint(s, 16, 32); err == nil {
			return &[3]int{int(v >> 16), int(v >> 8 & 0xff), int(v & 0xff)}
		}
	}
	bg := defaultBG
	return &bg
}

func setBG(bg *[3]int) {
	if bg != nil {
		bgSGR, sgrEnd = sgrFor(bg), hud.SoftSpanEnd
	} else {
		bgSGR, sgrEnd = "", hud.Reset
	}
}

// ---------------------------------------------------------------------------
// Painting
// ---------------------------------------------------------------------------

func clip(text string, maxVis int) string {
	if maxVis == 1 && hud.VisibleLen(text) > 1 {
		return ""
	}
	return hud.ClipANSI(text, maxVis, "")
}

func styleContentLines(text string, bg *[3]int, width int) []string {
	sgr := sgrFor(bg)
	var out []string
	for _, line := range strings.Split(text, "\n") {
		line = clip(line, width)
		pad := hud.Repeat(" ", width-hud.VisibleLen(line))
		if sgr != "" {
			out = append(out, sgr+line+sgr+pad)
		} else {
			out = append(out, line+pad)
		}
	}
	return out
}

// paintFrame paints the HUD.
//
// fill (full layout) fills every pane row with gray: a standalone multi-line HUD.
// thin (additive) leaves a black body with a single #2a2a2a content bar on the
// last row(s): herdr floors the pane at about 5 rows, and gray-filling them reads
// as a chunky slab.
//
// It always rewrites every row with absolute CUP. Enter on a focused HUD pane used
// to inject newlines and stack ghost status lines; full repaint + stdin drain +
// alt screen fix that.
func paintFrame(text string, bg *[3]int, cols, rows int, mode string) string {
	width := 80
	if cols > 0 {
		width = max(1, cols)
	}
	paneRows := max(1, rows)
	content := styleContentLines(text, bg, width)
	if len(content) > paneRows {
		content = content[:paneRows]
	}
	sgr := sgrFor(bg)
	var b strings.Builder
	b.WriteString("\x1b[?25l")
	if mode == "fill" {
		blank := sgr + hud.Repeat(" ", width)
		for i := 0; i < paneRows; i++ {
			cell := blank
			if i < len(content) {
				cell = content[i]
			}
			// Per-row absolute paint (no ED): no black flash, survives Enter.
			fmt.Fprintf(&b, "\x1b[%d;1H\x1b[2K%s", i+1, cell)
		}
		fmt.Fprintf(&b, "\x1b[%d;%dH", paneRows, width)
		return b.String()
	}
	// Erase-in-Line fills with the *current* bg. After painting chrome gray, a
	// bare EL on upper rows would leave a gray slab, so force black first.
	const black = "\x1b[48;2;0;0;0m"
	start := paneRows - len(content) + 1
	for i := 1; i <= paneRows; i++ {
		if i >= start && i < start+len(content) {
			fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[2K%s", i, black, content[i-start])
		} else {
			fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[2K%s%s", i, black, black, hud.Repeat(" ", width))
		}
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

func bar(pct float64, width, warn, crit int, on bool) string {
	pct = math.Max(0, math.Min(100, pct))
	filled := max(0, min(width, hud.Round(pct/100.0*float64(width))))
	fill := ""
	if filled > 0 {
		fill = colorByPct(hud.Repeat("█", filled), pct, warn, crit, on)
	}
	return fill + c(hud.Repeat("░", width-filled), hud.Dim, on)
}

// formatUSD prefixes ~: an API estimate, not an invoice.
func formatUSD(usd float64) string {
	switch {
	case math.IsNaN(usd) || usd <= 0:
		return "~$0"
	case usd < 0.01:
		return fmt.Sprintf("~$%.4f", usd)
	case usd < 1:
		return fmt.Sprintf("~$%.3f", usd)
	case usd < 100:
		return fmt.Sprintf("~$%.2f", usd)
	}
	return fmt.Sprintf("~$%.0f", usd)
}

func priceForModel(model string) (in, cache, out float64) {
	slug := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(slug, '/'); i >= 0 {
		slug = slug[i+1:]
	}
	for _, p := range apiPrices {
		if p.key == slug {
			return p.in, p.cache, p.out
		}
	}
	// Prefix match: gpt-5.6-terra-fast → terra rates
	for _, p := range apiPrices {
		if strings.Contains(slug, p.key) {
			return p.in, p.cache, p.out
		}
	}
	return 2.50, 0.25, 15.00 // unknown: Terra rates, the current default tier
}

type tokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

// estimateUsageUSD prices one last_token_usage block. Reasoning tokens are
// assumed included in output_tokens (Codex totals).
func estimateUsageUSD(u tokenUsage, model string) float64 {
	pIn, pCache, pOut := priceForModel(model)
	cached := max(0, min(u.CachedInputTokens, u.InputTokens))
	uncached := max(0, u.InputTokens-cached)
	out := max(0, u.OutputTokens)
	return (float64(uncached)*pIn + float64(cached)*pCache + float64(out)*pOut) / 1_000_000.0
}

func formatDuration(seconds float64) string {
	if seconds < 0 || math.IsNaN(seconds) {
		return ""
	}
	s := int64(seconds)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	m, s := s/60, s%60
	if m < 60 {
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm %ds", m, s)
	}
	h, m := m/60, m%60
	if h < 48 {
		if m != 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	d, h := h/24, h%24
	if h != 0 {
		return fmt.Sprintf("%dd %dh", d, h)
	}
	return fmt.Sprintf("%dd", d)
}

func formatResetCountdown(resetsAt *float64, now float64) string {
	if resetsAt == nil {
		return ""
	}
	remaining := *resetsAt - now
	if remaining <= 0 {
		return "elapsed" // stale session ledger: the window already rolled over
	}
	return formatDuration(remaining)
}

func shortModel(model string) string {
	m := strings.TrimSpace(model)
	if m == "" {
		return "codex"
	}
	if i := strings.LastIndexByte(m, '/'); i >= 0 {
		m = m[i+1:]
	}
	return m
}

func projectPathDisplay(cwd string) string {
	p := hud.Resolve(hud.ExpandUser(cwd))
	if p == hud.Resolve(hud.Home()) {
		return "~"
	}
	if name := hud.Basename(p); name != "" {
		return name
	}
	return p
}

// ---------------------------------------------------------------------------
// Codex home / config
// ---------------------------------------------------------------------------

func defaultCodexHome() string {
	if env := os.Getenv("CODEX_HOME"); env != "" {
		return hud.ExpandUser(env)
	}
	return filepath.Join(hud.Home(), ".codex")
}

func configLines(codexHome string) []string {
	raw, err := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil {
		return nil
	}
	return strings.Split(string(raw), "\n")
}

func tomlValue(s string) string {
	_, rhs, _ := strings.Cut(s, "=")
	return strings.Trim(strings.Trim(strings.TrimSpace(rhs), `"`), `'`)
}

func readDefaultModel(codexHome string) string {
	for _, line := range configLines(codexHome) {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "model") && strings.Contains(s, "=") && !strings.HasPrefix(s, "model_") {
			if rhs := tomlValue(s); rhs != "" {
				return rhs
			}
		}
	}
	return "codex"
}

func readDefaultEffort(codexHome string) string {
	for _, line := range configLines(codexHome) {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "model_reasoning_effort") && strings.Contains(s, "=") {
			return tomlValue(s)
		}
	}
	return ""
}

// readModelContextWindow is the effective window (models_cache × effective %):
// the Codex TUI uses that, the same as token_count.model_context_window once a
// turn has run.
func readModelContextWindow(codexHome, model string) int64 {
	if model == "" {
		return defaultContextWindow
	}
	data, ok := hud.ReadJSON(filepath.Join(codexHome, "models_cache.json")).(map[string]any)
	if !ok {
		return defaultContextWindow
	}
	models := hud.List(data["models"])
	slug := strings.TrimSpace(model)
	var match map[string]any
	for _, item := range models {
		if m, ok := item.(map[string]any); ok && m["slug"] == slug {
			match = m
			break
		}
	}
	if match == nil {
		for _, item := range models {
			if m, ok := item.(map[string]any); ok && strings.Contains(hud.Str(m["slug"]), slug) {
				match = m
				break
			}
		}
	}
	if match == nil {
		return defaultContextWindow
	}
	window := int64(defaultContextWindow)
	if raw := hud.Or(match["context_window"], match["max_context_window"]); hud.Truthy(raw) {
		if f, ok := hud.Num(raw); ok {
			window = int64(f)
		}
	}
	if pct, ok := hud.Num(match["effective_context_window_percent"]); ok && pct > 0 && pct <= 100 {
		window = int64(hud.Round(float64(window) * (pct / 100.0)))
	}
	return max(1, window)
}

var codexCmdRE = regexp.MustCompile(`(^|/)codex(\s|$)`)

// anyCodexRunning looks for the real Codex CLI, not our wrappers. This binary is
// excluded through "statusline" in its own name.
func anyCodexRunning() bool {
	found := false
	hud.ProcFiles("cmdline", func(_ int, raw []byte) {
		cmd := strings.ToLower(strings.ReplaceAll(string(raw), "\x00", " "))
		if strings.Contains(cmd, "statusline") || strings.Contains(cmd, "codex-herdr") || strings.Contains(cmd, "codex-proxy") {
			return
		}
		if codexCmdRE.MatchString(cmd) || strings.Contains(cmd, "codex-tui") {
			found = true
		}
	})
	return found
}

// latestShellSnapshot finds the live thread: Codex writes
// shell_snapshots/<session_id>.<nonce>.sh, and a fresh interactive session often
// has a snapshot and no rollout yet.
func latestShellSnapshot(codexHome string, now float64) (string, float64, bool) {
	matches, _ := filepath.Glob(filepath.Join(codexHome, "shell_snapshots", "*.sh"))
	best, bestMT := "", 0.0
	found := false
	for _, p := range matches {
		sid, _, _ := strings.Cut(filepath.Base(p), ".")
		if len(sid) < 20 || strings.Count(sid, "-") < 4 {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		mt := hud.Mtime(fi)
		if now-mt > snapshotMaxAge {
			continue
		}
		if !found || mt > bestMT {
			best, bestMT, found = sid, mt, true
		}
	}
	return best, bestMT, found
}

// ---------------------------------------------------------------------------
// Session index (sqlite + rollout scan)
// ---------------------------------------------------------------------------

type threadInfo struct {
	sessionID, rolloutPath, cwd, title, model, effort string
	tokensUsed                                        int64
	createdAt, updatedAt                              float64
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

func sqlStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

func sqlNum(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

func loadThreadsFromSQLite(codexHome string) []threadInfo {
	path := filepath.Join(codexHome, "state_5.sqlite")
	if !isFile(path) {
		return nil
	}
	db := hud.OpenRO(path, 500)
	if db == nil {
		return nil
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, rollout_path, cwd, title, model, reasoning_effort,
		tokens_used, created_at, updated_at
		FROM threads
		WHERE archived = 0 OR archived IS NULL
		ORDER BY updated_at DESC
		LIMIT 200`)
	if err != nil {
		return nil
	}
	type row struct{ v [9]any }
	var all []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.v[0], &r.v[1], &r.v[2], &r.v[3], &r.v[4], &r.v[5], &r.v[6], &r.v[7], &r.v[8]) != nil {
			rows.Close()
			return nil
		}
		all = append(all, r)
	}
	failed := rows.Err() != nil
	rows.Close()
	if failed {
		return nil
	}
	var out []threadInfo
	for _, r := range all {
		sid := sqlStr(r.v[0])
		p := sqlStr(r.v[1])
		if p == "" || !isFile(p) {
			// stale absolute path from another host: still keep it if under sessions
			p = findRolloutByID(codexHome, sid)
			if p == "" {
				continue
			}
		}
		out = append(out, threadInfo{
			sessionID: sid, rolloutPath: p, cwd: sqlStr(r.v[2]), title: sqlStr(r.v[3]),
			model: sqlStr(r.v[4]), effort: sqlStr(r.v[5]), tokensUsed: int64(sqlNum(r.v[6])),
			createdAt: sqlNum(r.v[7]), updatedAt: sqlNum(r.v[8]),
		})
	}
	return out
}

func walkRollouts(root string, keep func(name string) bool) []string {
	var out []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && keep(d.Name()) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func mtimeOf(p string) float64 {
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return hud.Mtime(fi)
}

// findRolloutByID: filenames embed the session id, rollout-…-<uuid>.jsonl.
func findRolloutByID(codexHome, sessionID string) string {
	if sessionID == "" {
		return ""
	}
	matches := walkRollouts(filepath.Join(codexHome, "sessions"), func(name string) bool {
		return strings.HasSuffix(name, ".jsonl") && strings.Contains(name, sessionID)
	})
	best, bestMT := "", -1.0
	for _, p := range matches {
		if mt := mtimeOf(p); mt > bestMT {
			best, bestMT = p, mt
		}
	}
	return best
}

func isRollout(name string) bool {
	return strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl")
}

// scanRolloutIndex is the fallback when sqlite is missing: recent files by mtime.
func scanRolloutIndex(codexHome string, limit int) []threadInfo {
	files := walkRollouts(filepath.Join(codexHome, "sessions"), isRollout)
	mt := make(map[string]float64, len(files))
	for _, p := range files {
		mt[p] = mtimeOf(p)
	}
	sort.SliceStable(files, func(i, j int) bool { return mt[files[i]] > mt[files[j]] })
	var out []threadInfo
	for _, p := range files[:min(limit, len(files))] {
		meta := readSessionMetaHead(p)
		sid := hud.Str(hud.Or(meta["session_id"], sidFromPath(p)))
		if sid == "" {
			continue
		}
		out = append(out, threadInfo{sessionID: sid, rolloutPath: p, cwd: hud.Str(meta["cwd"]),
			createdAt: mt[p], updatedAt: mt[p]})
	}
	return out
}

// sidFromPath: rollout-2026-07-06T17-00-27-019f3731-a05f-7473-828e-aeceb09e9fd3.jsonl
func sidFromPath(p string) string {
	name := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	if strings.HasPrefix(name, "rollout-") {
		if parts := strings.Split(name, "-"); len(parts) >= 6 {
			return strings.Join(parts[len(parts)-5:], "-")
		}
	}
	return ""
}

func readSessionMetaHead(path string) map[string]any {
	var meta map[string]any
	n := 0
	hud.EachLine(path, 0, func(line []byte) bool {
		if n++; n > 5 {
			return false
		}
		o := hud.ParseObject(line)
		if o["type"] == "session_meta" {
			meta = hud.Obj(o["payload"])
			return false
		}
		return true
	})
	if meta == nil {
		return map[string]any{}
	}
	return meta
}

func normCwd(cwd string) string {
	return hud.Resolve(hud.ExpandUser(cwd))
}

// threadAge prefers rollout mtime when present (sqlite updated_at can lag or
// stick).
func threadAge(t *threadInfo, now float64) float64 {
	return math.Max(0, now-math.Max(t.updatedAt, mtimeOf(t.rolloutPath)))
}

func inMux() bool {
	return envBool("TMUX") || envBool("HERDR_ENV")
}

// pickThread chooses which on-disk thread to read.
//
// Critical: when Codex is live (or we know the live session id from a shell
// snapshot), never fall back to an old cwd-matching thread. That is how we
// reported 88% context from an 18-day-old session while the TUI showed 0%.
func pickThread(threads []threadInfo, sessionID, cwd, liveSessionID string, codexLive bool, now float64) *threadInfo {
	if len(threads) == 0 && sessionID == "" && liveSessionID == "" {
		return nil
	}
	// Explicit / discovered session id wins when indexed.
	want := sessionID
	if want == "" {
		want = liveSessionID
	}
	if want != "" {
		for i := range threads {
			if threads[i].sessionID == want {
				return &threads[i]
			}
		}
		return nil // known id, no index row yet: the caller builds an empty snapshot
	}
	byUpdated := func(pool []*threadInfo) {
		sort.SliceStable(pool, func(i, j int) bool { return pool[i].updatedAt > pool[j].updatedAt })
	}
	if cwd != "" {
		norm := normCwd(cwd)
		var matches []*threadInfo
		for i := range threads {
			if threads[i].cwd != "" && normCwd(threads[i].cwd) == norm {
				matches = append(matches, &threads[i])
			}
		}
		if len(matches) > 0 {
			byUpdated(matches)
			best := matches[0]
			age := threadAge(best, now)
			// Live CLI + only stale ledgers for this cwd → do not use them.
			if codexLive && age > staleSession {
				return nil
			}
			// Inside mux without a live CLI: still avoid ancient sticky sessions.
			if !codexLive && age > staleSession && inMux() {
				return nil
			}
			return best
		}
		if inMux() || codexLive {
			return nil
		}
	}
	if len(threads) == 0 {
		return nil
	}
	pool := make([]*threadInfo, len(threads))
	for i := range threads {
		pool[i] = &threads[i]
	}
	byUpdated(pool)
	if codexLive && threadAge(pool[0], now) > staleSession {
		return nil
	}
	return pool[0]
}

// ---------------------------------------------------------------------------
// Rollout parse: token_count + turn_context
// ---------------------------------------------------------------------------

type rateWindow struct {
	UsedPercent   float64  `json:"usedPercent"`
	WindowMinutes int64    `json:"windowMinutes"`
	ResetsAt      *float64 `json:"resetsAt"`
}

type snapshot struct {
	SessionID       string      `json:"sessionId"`
	Cwd             string      `json:"cwd"`
	Title           string      `json:"title"`
	Model           string      `json:"model"`
	ReasoningEffort string      `json:"reasoningEffort"`
	Live            bool        `json:"live"`
	OpenedAt        *float64    `json:"openedAt"`
	UpdatedAt       *float64    `json:"updatedAt"`
	ContextUsed     int64       `json:"contextUsed"`
	ContextWindow   int64       `json:"contextWindow"`
	SessionTokens   int64       `json:"sessionTokens"`
	SessionCostUSD  *float64    `json:"sessionCostUsd"`
	LastUsage       tokenUsage  `json:"lastUsage"`
	TotalUsage      tokenUsage  `json:"totalUsage"`
	Primary         *rateWindow `json:"primaryLimit"`
	Secondary       *rateWindow `json:"secondaryLimit"`
	PlanType        string      `json:"planType"`
	Turns           int         `json:"turns"`
	RolloutPath     *string     `json:"rolloutPath"`
	WeeklyCostUSD   *float64    `json:"weeklyCostUsd"`
	MonthlyCostUSD  *float64    `json:"monthlyCostUsd"`
	WeeklyTokens    int64       `json:"weeklyTokens"`
	MonthlyTokens   int64       `json:"monthlyTokens"`
	CostNote        string      `json:"costNote"`
}

func parseUsage(v any) tokenUsage {
	d := hud.Obj(v)
	return tokenUsage{hud.I(d["input_tokens"]), hud.I(d["cached_input_tokens"]), hud.I(d["output_tokens"]),
		hud.I(d["reasoning_output_tokens"]), hud.I(d["total_tokens"])}
}

func parseRateWindow(v any) *rateWindow {
	d, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	pct, ok := hud.Num(d["used_percent"])
	if !ok {
		return nil
	}
	w := &rateWindow{UsedPercent: pct, WindowMinutes: hud.I(d["window_minutes"])}
	if r, ok := hud.Num(d["resets_at"]); ok {
		w.ResetsAt = &r
	}
	return w
}

type parsedRollout struct {
	sessionID, cwd, model, effort string
	openedAt, tokenTS             *float64
	lastToken                     map[string]any
	turns                         int
}

type rolloutCacheEntry struct {
	size  int64
	mtime float64
	res   parsedRollout
}

var rolloutCache = map[string]rolloutCacheEntry{}

func parseISO(v any) *float64 {
	s, _ := v.(string)
	if t, ok := hud.ParseISO(s, time.Local); ok {
		return &t
	}
	return nil
}

var (
	needleSessionMeta = []byte("session_meta")
	needleTurnContext = []byte("turn_context")
	needleTokenCount  = []byte("token_count")
	needleTaskStarted = []byte("task_started")
	needleModel       = []byte(`"model"`)
)

func turnModel(payload map[string]any, model string) string {
	if hud.Truthy(payload["model"]) {
		model = hud.Str(payload["model"])
	}
	settings := hud.Obj(hud.Obj(payload["collaboration_mode"])["settings"])
	if hud.Truthy(settings["model"]) {
		model = hud.Str(settings["model"])
	}
	return model
}

// parseRollout scans a rollout for the latest token_count + model/title hints,
// cached by (size, mtime) for --watch.
func parseRollout(path string) parsedRollout {
	fi, err := os.Stat(path)
	if err != nil {
		delete(rolloutCache, path)
		return parsedRollout{}
	}
	size, mtime := fi.Size(), hud.Mtime(fi)
	cached, hit := rolloutCache[path]
	if hit && cached.size == size && cached.mtime == mtime {
		return cached.res
	}
	res := parsedRollout{sessionID: sidFromPath(path)}
	ok := hud.EachLine(path, 0, func(raw []byte) bool {
		// Fast reject for huge files: only parse lines we care about.
		if !hud.ContainsAny(raw, needleSessionMeta, needleTurnContext, needleTokenCount, needleTaskStarted) {
			return true
		}
		var o map[string]any
		if json.Unmarshal(raw, &o) != nil {
			return true
		}
		payload := hud.Obj(o["payload"])
		ts := o["timestamp"]
		switch o["type"] {
		case "session_meta":
			res.sessionID = hud.Str(hud.Or(payload["session_id"], payload["id"], res.sessionID))
			if hud.Truthy(payload["cwd"]) {
				res.cwd = hud.Str(payload["cwd"])
			}
			if hud.Truthy(ts) && res.openedAt == nil {
				res.openedAt = parseISO(ts)
			}
		case "turn_context":
			res.model = turnModel(payload, res.model)
			settings := hud.Obj(hud.Obj(payload["collaboration_mode"])["settings"])
			if hud.Truthy(settings["reasoning_effort"]) {
				res.effort = hud.Str(settings["reasoning_effort"])
			}
			if hud.Truthy(payload["effort"]) {
				res.effort = hud.Str(payload["effort"])
			}
			if hud.Truthy(payload["cwd"]) && res.cwd == "" {
				res.cwd = hud.Str(payload["cwd"])
			}
		case "event_msg":
			switch payload["type"] {
			case "task_started":
				res.turns++
			case "token_count":
				res.lastToken = payload
				if hud.Truthy(ts) {
					res.tokenTS = parseISO(ts)
				}
			}
		}
		return true
	})
	if !ok {
		return cached.res
	}
	rolloutCache[path] = rolloutCacheEntry{size, mtime, res}
	return res
}

// ---------------------------------------------------------------------------
// Estimated $ spend (API rates × local token_count last_token_usage)
// ---------------------------------------------------------------------------

type bounds struct{ weekStart, weekEnd, monthStart, monthEnd float64 }

// calendarPeriodBounds is the local calendar week (Mon 00:00) and month.
func calendarPeriodBounds(now float64) bounds {
	t := hud.LocalFixed(now)
	wd := (int(t.Weekday()) + 6) % 7
	week := time.Date(t.Year(), t.Month(), t.Day()-wd, 0, 0, 0, 0, t.Location())
	month := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	return bounds{float64(week.Unix()), float64(week.AddDate(0, 0, 7).Unix()),
		float64(month.Unix()), float64(month.AddDate(0, 1, 0).Unix())}
}

// estimateSessionCost sums one rollout: each token_count's last_token_usage ×
// the model from the preceding turn_context.
func estimateSessionCost(path, defaultModel string) float64 {
	if !isFile(path) {
		return 0
	}
	model := defaultModel
	if model == "" {
		model = "codex"
	}
	usd := 0.0
	ok := hud.EachLine(path, 0, func(raw []byte) bool {
		if !hud.ContainsAny(raw, needleTokenCount, needleTurnContext, needleModel) {
			return true
		}
		var o map[string]any
		if json.Unmarshal(raw, &o) != nil {
			return true
		}
		payload := hud.Obj(o["payload"])
		switch {
		case o["type"] == "turn_context":
			model = turnModel(payload, model)
		case o["type"] == "event_msg" && payload["type"] == "token_count":
			usage := parseUsage(hud.Obj(payload["info"])["last_token_usage"])
			if usage.TotalTokens > 0 || usage.InputTokens > 0 {
				usd += estimateUsageUSD(usage, model)
			}
		}
		return true
	})
	if !ok {
		return 0
	}
	return usd
}

type periodCosts struct {
	weeklyUSD, monthlyUSD       float64
	weeklyTokens, monthlyTokens int64
}

// sumLocalPeriodCosts sums token_count events into calendar week/month. It
// under-counts other machines and any turn without a token_count stamp.
func sumLocalPeriodCosts(codexHome, defaultModel string, b bounds) periodCosts {
	var out periodCosts
	earliest := math.Min(b.weekStart, b.monthStart)
	files := walkRollouts(filepath.Join(codexHome, "sessions"), isRollout)
	sort.Strings(files)
	for _, path := range files {
		fi, err := os.Stat(path)
		if err != nil || hud.Mtime(fi) < earliest {
			continue
		}
		model := defaultModel
		hud.EachLine(path, 0, func(raw []byte) bool {
			if !hud.ContainsAny(raw, needleTokenCount, needleTurnContext) {
				return true
			}
			var o map[string]any
			if json.Unmarshal(raw, &o) != nil {
				return true
			}
			payload := hud.Obj(o["payload"])
			if o["type"] == "turn_context" {
				model = turnModel(payload, model)
				return true
			}
			if o["type"] != "event_msg" || payload["type"] != "token_count" {
				return true
			}
			sec := parseISO(hud.Str(o["timestamp"]))
			if sec == nil {
				return true
			}
			usage := parseUsage(hud.Obj(payload["info"])["last_token_usage"])
			if usage.TotalTokens <= 0 && usage.InputTokens <= 0 {
				return true
			}
			cost := estimateUsageUSD(usage, model)
			tok := usage.TotalTokens
			if tok == 0 {
				tok = usage.InputTokens + usage.OutputTokens
			}
			if b.weekStart <= *sec && *sec < b.weekEnd {
				out.weeklyUSD += cost
				out.weeklyTokens += tok
			}
			if b.monthStart <= *sec && *sec < b.monthEnd {
				out.monthlyUSD += cost
				out.monthlyTokens += tok
			}
			return true
		})
	}
	return out
}

var periodCache hud.PeriodCache[periodCosts]

func attachPeriodCosts(snap *snapshot, codexHome, defaultModel string, now float64) *snapshot {
	if snap == nil {
		return nil
	}
	b := calendarPeriodBounds(now)
	key := fmt.Sprintf("%.0f|%.0f|%.0f|%.0f", b.weekStart, b.weekEnd, b.monthStart, b.monthEnd)
	model := defaultModel
	if model == "" {
		model = snap.Model
	}
	costs := periodCache.Get(key, float64(time.Now().UnixNano())/1e9, periodCostTTL, func() periodCosts {
		return sumLocalPeriodCosts(codexHome, model, b)
	})
	snap.WeeklyCostUSD, snap.MonthlyCostUSD = &costs.weeklyUSD, &costs.monthlyUSD
	snap.WeeklyTokens, snap.MonthlyTokens = costs.weeklyTokens, costs.monthlyTokens
	return snap
}

// buildLiveEmptySnapshot is a fresh interactive session: Codex shows Context 0%
// before any turn lands. No rollout yet, so do not invent context from older
// threads.
func buildLiveEmptySnapshot(codexHome, sessionID, cwd, defaultModel, defaultEffort string, openedAt *float64, now float64) *snapshot {
	model := defaultModel
	if model == "" {
		model = "codex"
	}
	if sessionID == "" {
		sessionID = "live"
	}
	if openedAt == nil {
		openedAt = &now
	}
	updated := now
	return &snapshot{SessionID: sessionID, Cwd: cwd, Model: model, ReasoningEffort: defaultEffort, Live: true,
		OpenedAt: openedAt, UpdatedAt: &updated, ContextWindow: readModelContextWindow(codexHome, model),
		CostNote: "api_estimate"}
}

func buildSnapshot(codexHome string, thread *threadInfo, sessionID, defaultModel string, forceLive bool, now float64) *snapshot {
	path, sid := "", sessionID
	if thread != nil {
		path, sid = thread.rolloutPath, thread.sessionID
	}
	if path == "" && sid != "" {
		path = findRolloutByID(codexHome, sid)
	}
	if path == "" || !isFile(path) || sid == "" {
		return nil
	}
	parsed := parseRollout(path)
	last := hud.Obj(parsed.lastToken)
	info := hud.Obj(last["info"])
	rate := hud.Obj(last["rate_limits"])

	totalU := parseUsage(info["total_token_usage"])
	lastU := parseUsage(info["last_token_usage"])
	var contextWindow int64
	if w, ok := hud.Num(info["model_context_window"]); ok && w > 0 {
		contextWindow = int64(w)
	}
	// Context fill ≈ last request total tokens (Codex TUI "context-used"). Never
	// use cumulative session totals.
	contextUsed := lastU.TotalTokens
	if contextUsed <= 0 {
		contextUsed = lastU.InputTokens
	}
	sessionTokens := totalU.TotalTokens
	if sessionTokens <= 0 && thread != nil && thread.tokensUsed > 0 {
		sessionTokens = thread.tokensUsed
	}
	firstOf := func(vals ...string) string {
		for _, v := range vals {
			if v != "" {
				return v
			}
		}
		return ""
	}
	th := thread
	if th == nil {
		th = &threadInfo{}
	}
	model := firstOf(th.model, parsed.model, defaultModel)
	if contextWindow <= 0 {
		contextWindow = readModelContextWindow(codexHome, model)
	}

	// Rate limits are account-wide but only trustworthy while fresh.
	mtime := mtimeOf(path)
	ageRef := mtime
	if parsed.tokenTS != nil {
		ageRef = *parsed.tokenTS
	}
	var primary, secondary *rateWindow
	planType := ""
	if now-ageRef <= staleRateLimit {
		primary, secondary = parseRateWindow(rate["primary"]), parseRateWindow(rate["secondary"])
		if primary != nil && primary.WindowMinutes <= 0 {
			primary.WindowMinutes = fiveHourMinutes
		}
		if secondary != nil && secondary.WindowMinutes <= 0 {
			secondary.WindowMinutes = weeklyMinutes
		}
		planType = hud.Str(rate["plan_type"])
	}

	opened := parsed.openedAt
	if opened == nil && th.createdAt != 0 {
		c := th.createdAt
		opened = &c
	}
	age := now - mtime
	recent := age < 180
	live := forceLive || (recent && anyCodexRunning()) || (recent && inMux())
	// If this ledger is stale while a live CLI exists, the caller should have used
	// buildLiveEmptySnapshot instead; still don't mark ancient as live.
	if age > staleSession {
		live = false
	}
	var sessionCost *float64
	if usd := estimateSessionCost(path, firstOf(model, defaultModel)); usd > 0 {
		sessionCost = &usd
	}
	return &snapshot{
		SessionID: sid, Cwd: firstOf(th.cwd, parsed.cwd), Title: th.title, Model: model,
		ReasoningEffort: firstOf(th.effort, parsed.effort), Live: live, OpenedAt: opened, UpdatedAt: &mtime,
		ContextUsed: contextUsed, ContextWindow: contextWindow, SessionTokens: sessionTokens,
		SessionCostUSD: sessionCost, LastUsage: lastU, TotalUsage: totalU,
		Primary: primary, Secondary: secondary, PlanType: planType, Turns: parsed.turns,
		RolloutPath: &path, CostNote: "api_estimate",
	}
}

// ---------------------------------------------------------------------------
// Render
// ---------------------------------------------------------------------------

// Layouts:
//   additive (default): only fields the Codex TUI status_line does NOT already
//     show (it has model, cwd, context-used, five-hour-limit, weekly-limit, …)
//   full: standalone 3-line HUD (model/context/rate bars + our extras)

func layoutName(raw string) string {
	if raw == "" {
		raw = os.Getenv("CODEX_HUD_LAYOUT")
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "full", "complete", "verbose", "3", "three":
		return layoutFull
	}
	return layoutAdditive
}

func shortTitle(title string, limit int) string {
	t := strings.TrimSpace(strings.ReplaceAll(title, "\n", " "))
	if len([]rune(t)) > limit {
		return hud.Runes(t, limit-3) + "…"
	}
	return t
}

func renderIdentity(s *snapshot, color bool) string {
	model := shortModel(s.Model)
	if s.ReasoningEffort != "" {
		model += " · " + s.ReasoningEffort
	}
	parts := []string{c("["+model+"]", hud.Cyan, color)}
	if s.Cwd != "" {
		parts = append(parts, c(projectPathDisplay(s.Cwd), hud.Yellow, color))
	}
	if s.Title != "" {
		parts = append(parts, c(shortTitle(s.Title, 36), hud.Dim, color))
	}
	if s.Live {
		parts = append(parts, c("● live", hud.Green, color))
	} else {
		parts = append(parts, c("○ idle", hud.Dim, color))
	}
	return strings.Join(parts, " │ ")
}

// renderSessionMeta is title / live / time / turns, none of them in the TUI row.
func renderSessionMeta(s *snapshot, color bool, now float64) string {
	var parts []string
	if s.Live {
		parts = append(parts, c("● live", hud.Green, color))
	} else {
		parts = append(parts, c("○ idle", hud.Dim, color))
	}
	if s.Title != "" {
		parts = append(parts, c(shortTitle(s.Title, 40), hud.Cyan, color))
	}
	parts = append(parts, timeTurns(s, color, now)...)
	return strings.Join(parts, " │ ")
}

func timeTurns(s *snapshot, color bool, now float64) []string {
	var parts []string
	if s.OpenedAt != nil && *s.OpenedAt != 0 {
		if dur := formatDuration(now - *s.OpenedAt); dur != "" {
			parts = append(parts, c("Time", hud.Dim, color)+" "+c(dur, hud.Dim, color))
		}
	}
	if s.Turns > 0 {
		parts = append(parts, c("Turns", hud.Dim, color)+" "+c(strconv.Itoa(s.Turns), hud.Dim, color))
	}
	return parts
}

// renderSessionSpend is Σ tokens + session est $, unique to our HUD.
func renderSessionSpend(s *snapshot, color bool) string {
	var bits []string
	if s.SessionTokens > 0 {
		bits = append(bits, hud.FormatTokens(float64(s.SessionTokens)))
	}
	if s.SessionCostUSD != nil && *s.SessionCostUSD > 0 {
		bits = append(bits, formatUSD(*s.SessionCostUSD))
	}
	if len(bits) == 0 {
		return ""
	}
	return c("Σ", hud.Dim, color) + " " + c(strings.Join(bits, " · "), hud.Magenta, color)
}

func renderContext(s *snapshot, color bool, warn, crit int, now float64) string {
	used, total := float64(s.ContextUsed), float64(s.ContextWindow)
	pct := 0.0
	if total > 0 {
		pct = used / total * 100.0
	}
	var painted string
	switch {
	case total > 0:
		painted = colorByPct(fmt.Sprintf("%d%% (%s/%s)", hud.Round(pct), hud.FormatTokens(used), hud.FormatTokens(total)), pct, warn, crit, color)
	case used != 0:
		painted = c(hud.FormatTokens(used), hud.Dim, color)
	default:
		painted = c("0% used", hud.Green, color)
	}
	parts := []string{c("Context", hud.Dim, color) + " " + bar(pct, 10, warn, crit, color) + " " + painted}
	parts = append(parts, timeTurns(s, color, now)...)
	if spend := renderSessionSpend(s, color); spend != "" {
		parts = append(parts, spend)
	}
	if pct >= float64(crit) && total > 0 {
		parts = append(parts, c("⚠ context critical", hud.Red, color))
	} else if pct >= float64(warn) && total > 0 {
		parts = append(parts, c("⚠ context high", hud.Yellow, color))
	}
	return strings.Join(parts, " │ ")
}

func limitLabel(w *rateWindow) string {
	mins := w.WindowMinutes
	switch {
	case mins <= 0:
		return "limit"
	case mins >= 240 && mins <= 360:
		return "5h"
	case mins >= 10000: // ~weekly
		return "week"
	case mins >= 1400: // ~day
		return "day"
	case mins >= 60:
		return fmt.Sprintf("%dh", mins/60)
	}
	return fmt.Sprintf("%dm", mins)
}

// renderPeriodCosts groups the weekly/monthly estimates, marked ~: ChatGPT Plus
// is not metered this way.
func renderPeriodCosts(s *snapshot, color, leadingSep bool) string {
	var bits []string
	if s.WeeklyCostUSD != nil && *s.WeeklyCostUSD > 0 {
		bits = append(bits, "week "+formatUSD(*s.WeeklyCostUSD))
	}
	if s.MonthlyCostUSD != nil && *s.MonthlyCostUSD > 0 {
		bits = append(bits, "month "+formatUSD(*s.MonthlyCostUSD))
	}
	if len(bits) == 0 {
		return ""
	}
	body := c(strings.Join(bits, " · "), hud.Magenta, color)
	if leadingSep {
		return c(" · est ", hud.Dim, color) + body
	}
	return c("est ", hud.Dim, color) + body
}

func renderUsage(s *snapshot, color bool, warn, crit int, now float64) string {
	var bits []string
	for _, w := range []*rateWindow{s.Primary, s.Secondary} {
		if w == nil {
			continue
		}
		pctStr := colorByPct(fmt.Sprintf("%d%%", hud.Round(w.UsedPercent)), w.UsedPercent, warn, crit, color)
		resetPart := ""
		if reset := formatResetCountdown(w.ResetsAt, now); reset != "" {
			resetPart = c(" · resets "+reset, hud.Dim, color)
		}
		bits = append(bits, c(limitLabel(w), hud.Dim, color)+" "+bar(w.UsedPercent, 8, warn, crit, color)+" "+pctStr+resetPart)
	}
	costPart := renderPeriodCosts(s, color, true)
	if len(bits) == 0 {
		if costPart != "" {
			return c("Usage", hud.Dim, color) + costPart
		}
		return c("Usage — (no rate-limit data yet)", hud.Dim, color)
	}
	plan := ""
	if s.PlanType != "" {
		plan = c(" · "+s.PlanType, hud.Dim, color)
	}
	return c("Usage", hud.Dim, color) + " " + strings.Join(bits, c(" · ", hud.Dim, color)) + plan + costPart
}

// renderAdditive is the compact strip for use *with* the Codex TUI status_line:
// live · title · time · turns · Σ tokens · ~$session · est week/month ~$
func renderAdditive(s *snapshot, color bool, now float64) string {
	parts := []string{renderSessionMeta(s, color, now)}
	if spend := renderSessionSpend(s, color); spend != "" {
		parts = append(parts, spend)
	}
	if costs := renderPeriodCosts(s, color, false); costs != "" {
		parts = append(parts, costs)
	}
	return strings.Join(parts, " │ ")
}

func renderText(s *snapshot, color bool, warn, crit int, layout string, now float64) string {
	if s == nil {
		return c("no Codex session for this cwd", hud.Dim, color)
	}
	if layout == layoutAdditive {
		return renderAdditive(s, color, now)
	}
	return renderIdentity(s, color) + "\n" + renderContext(s, color, warn, crit, now) + "\n" + renderUsage(s, color, warn, crit, now)
}

// ---------------------------------------------------------------------------
// Collection
// ---------------------------------------------------------------------------

func collectSnapshot(codexHome, cwd, sessionID string, now float64) *snapshot {
	defaultModel := readDefaultModel(codexHome)
	defaultEffort := readDefaultEffort(codexHome)
	codexLive := anyCodexRunning()

	// Live session id from shell snapshot (present even before first rollout).
	liveSID, liveOpened, hasSnap := latestShellSnapshot(codexHome, now)
	var liveOpenedPtr *float64
	if hasSnap {
		liveOpenedPtr = &liveOpened
	}
	// Explicit --session wins over discovery.
	focus := ""
	if sessionID == "" && codexLive {
		focus = liveSID
	}

	threads := loadThreadsFromSQLite(codexHome)
	if len(threads) == 0 {
		threads = scanRolloutIndex(codexHome, 80)
	}
	finish := func(s *snapshot) *snapshot { return attachPeriodCosts(s, codexHome, defaultModel, now) }

	thread := pickThread(threads, sessionID, cwd, focus, codexLive, now)
	if thread != nil {
		// Guard: a cwd match that is stale while a live CLI is up (pickThread
		// should already have filtered it) falls through to the empty snapshot.
		if !codexLive || threadAge(thread, now) <= staleSession {
			return finish(buildSnapshot(codexHome, thread, "", defaultModel, codexLive, now))
		}
	}

	// Explicit session id with a rollout path (not in sqlite yet).
	if sessionID != "" {
		if built := buildSnapshot(codexHome, nil, sessionID, defaultModel, false, now); built != nil {
			return finish(built)
		}
		if codexLive {
			return finish(buildLiveEmptySnapshot(codexHome, sessionID, cwd, defaultModel, defaultEffort, nil, now))
		}
		return nil
	}

	// Live Codex, no fresh ledger: match TUI (Context 0%, configured model).
	if codexLive {
		return finish(buildLiveEmptySnapshot(codexHome, liveSID, cwd, defaultModel, defaultEffort, liveOpenedPtr, now))
	}

	// CLI not running: allow historical last session for this cwd (idle review).
	if cwd != "" && len(threads) > 0 {
		if hist := pickThread(threads, "", cwd, "", false, now); hist != nil {
			return finish(buildSnapshot(codexHome, hist, "", defaultModel, false, now))
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// CLI
// ---------------------------------------------------------------------------

func watchLoop(codexHome, cwd, sessionID string, intervalMS int, color bool, warn, crit int, layout string) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var bg *[3]int
	if color {
		bg = resolveBG()
	}
	setBG(bg)
	interval := time.Duration(math.Max(0.2, float64(intervalMS)/1000.0) * float64(time.Second))
	mode := "thin"
	if layout == layoutFull {
		mode = "fill"
	}

	// Alternate screen + cbreak + stdin drain: Enter on a focused HUD pane must
	// not scroll/stack ghost status lines into the viewport.
	restore := hud.Cbreak()
	stopDrain := make(chan struct{})
	drained := make(chan struct{})
	// Alt screen + force a black body so chrome gray never sticks as the pane
	// default (which made empty rows look like a chunky gray slab).
	fmt.Print("\x1b[?1049h\x1b[?25l\x1b[?7l\x1b]11;#000000\x1b\\\x1b[48;2;0;0;0m\x1b[H\x1b[2J")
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
	for {
		now := hud.Now()
		text := renderText(collectSnapshot(codexHome, cwd, sessionID, now), color, warn, crit, layout, now)
		// Always absolute-repaint every row: it heals Enter/scroll ghosts and is
		// cheap (one CUP+EL per pane row).
		fmt.Print(paintFrame(text, bg, hud.TermCols(), hud.TermRows("CODEX_HUD_PANE_ROWS"), mode))
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// Main is `agent-statusline -codex`.
func Main(args []string) int {
	fs := flag.NewFlagSet("agent-statusline -codex", flag.ContinueOnError)
	watch := fs.Bool("watch", false, "Live refresh strip")
	fs.Bool("once", false, "Print once (default)")
	asJSON := fs.Bool("json", false, "Machine-readable JSON")
	cwdFlag := fs.String("cwd", "", "Focus sessions for this working directory")
	sessionFlag := fs.String("session", "", "Focus this session id")
	homeFlag := fs.String("codex-home", "", "Codex home (default: $CODEX_HOME or ~/.codex)")
	layoutFlag := fs.String("layout", "", "additive (default): omit what the Codex TUI already shows; full: standalone 3-line HUD. Env: CODEX_HUD_LAYOUT")
	defInterval := defaultRefreshMS
	if n, err := strconv.Atoi(os.Getenv("CODEX_HUD_INTERVAL_MS")); err == nil && n != 0 {
		defInterval = n
	}
	interval := fs.Int("interval", defInterval, "Watch interval in ms")
	noColor := fs.Bool("no-color", false, "Disable ANSI colors")
	warn := fs.Int("warn", defaultWarn, "Warn threshold")
	crit := fs.Int("crit", defaultCrit, "Critical threshold")
	version := fs.Bool("version", false, "Print the version")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch *layoutFlag {
	case "", layoutAdditive, layoutFull:
	default:
		fmt.Fprintf(os.Stderr, "invalid -layout %q\n", *layoutFlag)
		return 2
	}
	if *version {
		fmt.Println(userAgent)
		return 0
	}

	codexHome := defaultCodexHome()
	if *homeFlag != "" {
		codexHome = hud.ExpandUser(*homeFlag)
	}
	cwd := *cwdFlag
	if cwd == "" {
		cwd = os.Getenv("CODEX_HUD_CWD")
	}
	sessionID := *sessionFlag
	if sessionID == "" {
		sessionID = os.Getenv("CODEX_SESSION_ID")
	}
	layout := layoutName(*layoutFlag)
	color := useColor(!*noColor)

	if *watch {
		watchLoop(codexHome, cwd, sessionID, *interval, color, *warn, *crit, layout)
		return 0
	}
	now := hud.Now()
	snap := collectSnapshot(codexHome, cwd, sessionID, now)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		_ = enc.Encode(snap)
		return 0
	}
	var bg *[3]int
	if color {
		bg = resolveBG()
	}
	setBG(bg)
	text := renderText(snap, color, *warn, *crit, layout, now)
	if !hud.IsTTY(1) || *noColor {
		fmt.Println(text)
		return 0
	}
	mode := "thin"
	if layout == layoutFull {
		mode = "fill"
	}
	switch strings.TrimSpace(os.Getenv("CODEX_HUD_FILL")) {
	case "1", "true", "yes":
		mode = "fill"
	}
	rows := 1
	if mode == "thin" {
		rows = hud.TermRows("CODEX_HUD_PANE_ROWS")
	}
	fmt.Println(paintFrame(text, bg, hud.TermCols(), rows, mode))
	return 0
}
