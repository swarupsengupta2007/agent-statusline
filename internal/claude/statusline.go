package claude

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/swarupsengupta2007/configs/platform/statusline/internal/hud"
)

const (
	eighths = " ▏▎▍▌▋▊▉" // partial last cell of a bar, by eighths
	// The empty track is one fixed grey, painted as solid cells and as the
	// background of the partial cell, so the bar has no seam between fill and
	// track.
	trackFg = "\x1b[38;5;240m"
	trackBg = "\x1b[48;5;240m"

	scanCache        = "claude-statusline.json"
	scanCacheVersion = 1
	// Read at most this much of a transcript per render. A resumed multi-MB
	// session catches up over a few renders instead of stalling the first one.
	scanMaxBytes = 4 * 1024 * 1024
	vcsTimeout   = time.Second
	stdinTimeout = 2 * time.Second
)

var permissionModes = map[string][2]string{
	"bypassPermissions": {"bypass", hud.Red},
	"acceptEdits":       {"accept edits", hud.Yellow},
	"plan":              {"plan", hud.Cyan},
	"auto":              {"auto", hud.Yellow},
	"dontAsk":           {"don't ask", hud.Yellow},
}

var c = hud.Paint

// ---------------------------------------------------------------------------
// Formatting
// ---------------------------------------------------------------------------

func clip(text string, maxVis int) string {
	return hud.ClipANSI(text, maxVis, hud.Reset)
}

// pctColor is the SGR code for how bad pct is. warn > crit means low values
// are the bad ones.
func pctColor(pct, warn, crit float64) string {
	var bad, worse bool
	if warn > crit {
		bad, worse = pct <= warn, pct <= crit
	} else {
		bad, worse = pct >= warn, pct >= crit
	}
	switch {
	case worse:
		return hud.Red
	case bad:
		return hud.Yellow
	}
	return hud.Green
}

func colorByPct(text string, pct, warn, crit float64, on bool) string {
	return c(text, pctColor(pct, warn, crit), on)
}

// bar fills to pct in eighths of a cell, so 81% and 84% no longer look alike.
// With colour on, the track is solid grey and the partial cell sits on a grey
// background, so the unfilled part of that cell is track, not terminal black.
func bar(pct float64, width int, warn, crit float64, on bool) string {
	pct = math.Max(0, math.Min(100, pct))
	units := hud.Round(pct / 100.0 * float64(width) * 8)
	full, part := units/8, units%8
	cells := full
	if part > 0 {
		cells++
	}
	fg := pctColor(pct, warn, crit)
	out := c(hud.Repeat("█", full), fg, on)
	if part > 0 {
		out += c(string([]rune(eighths)[part]), fg+trackBg, on)
	}
	if !on {
		return out + hud.Repeat("░", width-cells)
	}
	return out + c(hud.Repeat("█", width-cells), trackFg, on)
}

func formatTokens(n float64) string {
	return strings.ReplaceAll(hud.FormatTokens(n), ".0M", "M")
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
	hours := mins / 60
	days := hours / 24
	if days > 0 {
		if h := hours % 24; h != 0 {
			return fmt.Sprintf("%dd%dh", days, h)
		}
		return fmt.Sprintf("%dd", days)
	}
	if m := mins % 60; m != 0 {
		return fmt.Sprintf("%dh%dm", hours, m)
	}
	return fmt.Sprintf("%dh", hours)
}

func formatUSD(usd float64, approx bool) string {
	var s string
	switch {
	case math.IsNaN(usd) || usd <= 0:
		s = "$0"
	case usd >= 100:
		s = fmt.Sprintf("$%.0f", usd)
	case usd >= 10:
		s = strings.ReplaceAll(fmt.Sprintf("$%.1f", usd), ".0", "")
	case usd >= 0.01:
		s = fmt.Sprintf("$%.2f", usd)
	default:
		s = fmt.Sprintf("$%.3f", usd)
	}
	if approx {
		return "~" + s
	}
	return s
}

// ---------------------------------------------------------------------------
// Inputs
// ---------------------------------------------------------------------------

// readPayload returns Claude's statusline JSON. It never blocks on a terminal or
// a silent pipe.
func readPayload() map[string]any {
	if hud.IsTTY(0) || !hud.StdinReady(stdinTimeout) {
		return map[string]any{}
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return map[string]any{}
	}
	return hud.ParseObject(raw)
}

// ---------------------------------------------------------------------------
// Transcript facts (incremental: only new bytes are read on each render)
// ---------------------------------------------------------------------------

type facts struct {
	CustomTitle    string `json:"customTitle"`
	AITitle        string `json:"aiTitle"`
	PermissionMode string `json:"permissionMode"`
	FirstPrompt    string `json:"firstPrompt"`
}

type scanEntry struct {
	facts
	Offset int64   `json:"offset"`
	Seen   float64 `json:"seen"`
}

type scanCacheFile struct {
	Version  int                   `json:"version"`
	Sessions map[string]*scanEntry `json:"sessions"`
}

func firstPrompt(rec map[string]any) string {
	if hud.Truthy(rec["isMeta"]) || hud.Truthy(rec["isSidechain"]) {
		return ""
	}
	text := ""
	switch content := hud.Obj(rec["message"])["content"].(type) {
	case string:
		text = content
	case []any:
		for _, item := range content {
			m, ok := item.(map[string]any)
			if ok && m["type"] == "text" {
				text = hud.Str(m["text"])
				break
			}
		}
	}
	text = strings.TrimSpace(text)
	// Slash commands, hook output and caveats are wrapped in <tags>; they are the
	// harness talking, not the user.
	if text == "" || strings.HasPrefix(text, "<") {
		return ""
	}
	return hud.Runes(strings.Join(strings.Fields(text), " "), 200)
}

var (
	needleCustomTitle = []byte(`"type":"custom-title"`)
	needleAITitle     = []byte(`"type":"ai-title"`)
	needlePermission  = []byte(`"type":"permission-mode"`)
	needleUser        = []byte(`"type":"user"`)
)

func scanTranscript(home, transcript string, now float64) facts {
	var f facts
	if transcript == "" {
		return f
	}
	fi, err := os.Stat(transcript)
	if err != nil {
		return f
	}
	size := fi.Size()

	cachePath := filepath.Join(home, "cache", scanCache)
	var cache scanCacheFile
	if raw, err := os.ReadFile(cachePath); err == nil {
		if json.Unmarshal(raw, &cache) != nil || cache.Version != scanCacheVersion {
			cache = scanCacheFile{}
		}
	}
	if cache.Sessions == nil {
		cache.Sessions = map[string]*scanEntry{}
	}
	offset := int64(0)
	if entry := cache.Sessions[transcript]; entry != nil {
		offset = entry.Offset
		if offset > size { // truncated or replaced: start over
			offset = 0
		} else {
			f = entry.facts
		}
	}
	if offset == size {
		return f
	}

	file, err := os.Open(transcript)
	if err != nil {
		return f
	}
	defer file.Close()
	chunk := make([]byte, min(scanMaxBytes, size-offset))
	n, err := file.ReadAt(chunk, offset)
	if err != nil && err != io.EOF {
		return f
	}
	chunk = chunk[:n]
	end := -1
	for i := len(chunk) - 1; i >= 0; i-- {
		if chunk[i] == '\n' {
			end = i
			break
		}
	}
	if end < 0 {
		return f // no complete line yet
	}
	for _, line := range splitLines(chunk[:end+1]) {
		if !hud.ContainsAny(line, needleCustomTitle, needleAITitle, needlePermission) &&
			(f.FirstPrompt != "" || !hud.ContainsAny(line, needleUser)) {
			continue
		}
		var rec map[string]any
		if json.Unmarshal(line, &rec) != nil {
			continue
		}
		kind, _ := rec["type"].(string)
		switch {
		case kind == "custom-title" && hud.Truthy(rec["customTitle"]):
			f.CustomTitle = hud.Str(rec["customTitle"])
		case kind == "ai-title" && hud.Truthy(rec["aiTitle"]):
			f.AITitle = hud.Str(rec["aiTitle"])
		case kind == "permission-mode" && hud.Truthy(rec["permissionMode"]):
			f.PermissionMode = hud.Str(rec["permissionMode"])
		case kind == "user" && f.FirstPrompt == "":
			f.FirstPrompt = firstPrompt(rec)
		}
	}

	// Keep the cache to the sessions touched most recently.
	cache.Sessions[transcript] = &scanEntry{facts: f, Offset: offset + int64(end) + 1, Seen: now}
	if len(cache.Sessions) > 32 {
		keys := make([]string, 0, len(cache.Sessions))
		for k := range cache.Sessions {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return cache.Sessions[keys[i]].Seen > cache.Sessions[keys[j]].Seen })
		for _, k := range keys[32:] {
			delete(cache.Sessions, k)
		}
	}
	cache.Version = scanCacheVersion
	if blob, err := json.Marshal(cache); err == nil {
		_ = hud.AtomicWrite(cachePath, blob)
	}
	return f
}

func splitLines(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		i := 0
		for i < len(b) && b[i] != '\n' {
			i++
		}
		out = append(out, b[:i])
		if i == len(b) {
			break
		}
		b = b[i+1:]
	}
	return out
}

// ---------------------------------------------------------------------------
// VCS
// ---------------------------------------------------------------------------

type vcsInfo struct {
	Kind   string `json:"kind,omitempty"`
	Branch string `json:"branch,omitempty"`
	Dirty  bool   `json:"dirty"`
	Ahead  int    `json:"ahead"`
	Behind int    `json:"behind"`
	OID    string `json:"oid,omitempty"`
}

// MarshalJSON keeps "no repository" an empty object in --json.
func (v vcsInfo) MarshalJSON() ([]byte, error) {
	if v.Kind == "" {
		return []byte("{}"), nil
	}
	type plain vcsInfo
	return json.Marshal(plain(v))
}

var vcsEnv = []string{"GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"}

func vcsState(cwd string) vcsInfo {
	if cwd == "" {
		return vcsInfo{}
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return vcsInfo{}
	}
	if out, ok := hud.Output(vcsTimeout, vcsEnv, "git", "-C", cwd, "status", "--porcelain=v2", "--branch"); ok {
		st := vcsInfo{Kind: "git"}
		for _, line := range strings.Split(out, "\n") {
			switch {
			case strings.HasPrefix(line, "# branch.head "):
				if head := strings.SplitN(line, " ", 3)[2]; head != "(detached)" {
					st.Branch = head
				}
			case strings.HasPrefix(line, "# branch.oid ") && st.Branch == "":
				st.OID = hud.Runes(strings.SplitN(line, " ", 3)[2], 7)
			case strings.HasPrefix(line, "# branch.ab "):
				for _, tok := range strings.Fields(line)[2:] {
					n, _ := strconv.Atoi(tok[1:])
					if tok[0] == '+' {
						st.Ahead = n
					} else if tok[0] == '-' {
						st.Behind = n
					}
				}
			case line != "" && !strings.HasPrefix(line, "#"):
				st.Dirty = true
			}
		}
		if st.Branch == "" && st.OID != "" {
			st.Branch = st.OID
		}
		return st
	}
	if _, err := exec.LookPath("svn"); err == nil {
		if rel, ok := hud.Output(vcsTimeout, vcsEnv, "svn", "info", "--show-item", "relative-url", cwd); ok {
			if rel = strings.TrimSpace(rel); rel != "" {
				return vcsInfo{Kind: "svn", Branch: strings.TrimLeft(rel, "^/")}
			}
		}
	}
	return vcsInfo{}
}

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------

type period struct {
	WeeklyCostUSD  float64 `json:"weeklyCostUsd"`
	MonthlyCostUSD float64 `json:"monthlyCostUsd"`
	WeekSource     string  `json:"weekSource"`
}

type state struct {
	Billing          string         `json:"billing"`
	CWD              string         `json:"cwd"`
	Home             string         `json:"home"`
	Now              float64        `json:"now"`
	Period           period         `json:"period"`
	RateLimits       rateLimits     `json:"rateLimits"`
	RateLimitsSource string         `json:"rateLimitsSource"`
	Transcript       facts          `json:"transcript"`
	VCS              vcsInfo        `json:"vcs"`
	Payload          map[string]any `json:"-"`
}

func collect(payload map[string]any, now float64) state {
	home := resolveHome(payload)

	// 5h / weekly windows belong to a subscription. An API-key, gateway or
	// Enterprise (credits) home never shows, caches or anchors on them, whatever
	// the payload carries; a spend_limit is its own meter and stays.
	ws := hud.Obj(payload["workspace"])
	cwd := hud.Str(hud.Or(ws["current_dir"], payload["cwd"], ""))
	projectDir := hud.Str(hud.Or(ws["project_dir"], cwd))
	billing := authMode(home, projectDir)
	subscription := billing == "subscription"

	raw := map[string]any{}
	for k, v := range hud.Obj(payload["rate_limits"]) {
		if subscription || k == "spend_limit" {
			raw[k] = v
		}
	}

	// rate_limits arrive only after a session's first API response; keep the last
	// ones per profile so a fresh session shows its quota straight away. A payload
	// can also carry one window without the other; the cached one fills in until
	// its reset passes, and the merged set is what gets saved, so the gap never
	// wipes the cache.
	source := ""
	if len(raw) > 0 {
		source = "payload"
	}
	limits := sanitizeRateLimits(raw)
	switch {
	case !limits.empty() && subscription:
		cached := loadRateLimits(home, now)
		if limits.FiveHour == nil {
			limits.FiveHour = cached.FiveHour
		}
		if limits.SevenDay == nil {
			limits.SevenDay = cached.SevenDay
		}
		saveRateLimits(home, limits, now)
	case limits.empty() && subscription:
		limits = loadRateLimits(home, now)
		source = ""
		if !limits.empty() {
			source = "cache"
		}
	}

	rep := buildReport(home, reportOpts{now: now, limits: &limits, projectDir: projectDir, ttl: -1})

	return state{
		Billing: billing, CWD: cwd, Home: home, Now: now,
		Period:     period{rep.WeeklyCostUSD, rep.MonthlyCostUSD, rep.Window.WeekSource},
		RateLimits: limits, RateLimitsSource: source,
		Transcript: scanTranscript(home, hud.Str(payload["transcript_path"]), now),
		VCS:        vcsState(cwd),
		Payload:    payload,
	}
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

type part struct {
	text string
	rank int
}

// fit joins parts; with a width, it drops the least important (highest rank)
// first.
func fit(parts []part, sep string, width int) string {
	kept := parts[:0:0]
	for _, p := range parts {
		if p.text != "" {
			kept = append(kept, p)
		}
	}
	join := func() string {
		out := make([]string, len(kept))
		for i, p := range kept {
			out[i] = p.text
		}
		return strings.Join(out, sep)
	}
	if width > 0 {
		for len(kept) > 1 && hud.VisibleLen(join()) > width {
			worst := 0
			for i, p := range kept {
				if p.rank >= kept[worst].rank {
					worst = i
				}
			}
			if kept[worst].rank == 0 {
				break
			}
			kept = append(kept[:worst], kept[worst+1:]...)
		}
		return clip(join(), width)
	}
	return join()
}

func renderLine1(st state, on bool, width int) string {
	d := st.Payload
	model := hud.Obj(d["model"])
	name := hud.Str(hud.Or(model["display_name"], model["id"], "Claude"))
	head := c("["+name+"]", hud.Bold+hud.Cyan, on)
	var flags []string
	if effort := hud.Obj(d["effort"])["level"]; hud.Truthy(effort) {
		flags = append(flags, c(hud.Str(effort), hud.Magenta, on))
	}
	if d["fast_mode"] == true {
		flags = append(flags, c("fast", hud.Yellow, on))
	}
	if billed := map[string]string{"api_key": "API", "gateway": "gateway", "enterprise": "Enterprise"}[st.Billing]; billed != "" {
		flags = append(flags, c(billed, hud.Yellow, on))
	}
	if len(flags) > 0 {
		head += " " + strings.Join(flags, c(" · ", hud.Dim, on))
	}
	parts := []part{{head, 0}}

	where := ""
	if st.CWD != "" {
		dirname := filepath.Base(strings.TrimRight(st.CWD, "/"))
		if strings.TrimRight(st.CWD, "/") == "" {
			dirname = st.CWD
		}
		where = c(dirname, hud.Yellow, on)
		if v := st.VCS; v.Branch != "" {
			label := v.Branch
			if v.Dirty {
				label += "*"
			}
			if v.Kind == "svn" {
				label = "svn " + label
			}
			arrows := ""
			if v.Ahead != 0 {
				arrows += fmt.Sprintf("↑%d", v.Ahead)
			}
			if v.Behind != 0 {
				arrows += fmt.Sprintf("↓%d", v.Behind)
			}
			if arrows != "" {
				arrows = " " + arrows
			}
			where += " " + c("("+label+arrows+")", hud.Magenta, on)
		}
	}
	parts = append(parts, part{where, 1})

	pr := hud.Obj(d["pr"])
	if hud.Truthy(pr["number"]) {
		mark := "#"
		if pr["kind"] == "mr" {
			mark = "!"
		}
		suffix, code := "", hud.Cyan
		switch hud.Str(pr["review_state"]) {
		case "approved":
			suffix, code = " ✓", hud.Green
		case "changes_requested":
			suffix, code = " ✗", hud.Red
		case "draft":
			suffix, code = " draft", hud.Dim
		}
		parts = append(parts, part{c("PR "+mark+hud.Str(pr["number"])+suffix, code, on), 3})
	}
	wt := hud.Or(hud.Obj(d["worktree"])["name"], hud.Obj(d["workspace"])["git_worktree"])
	if hud.Truthy(wt) {
		parts = append(parts, part{c("wt:"+hud.Str(wt), hud.Dim, on), 5})
	}

	tr := st.Transcript
	title := hud.Str(hud.Or(d["session_name"], tr.CustomTitle, tr.AITitle, tr.FirstPrompt, ""))
	if title != "" {
		parts = append(parts, part{c(hud.Shorten(title, 40), hud.Dim, on), 4})
	}
	if agent := hud.Obj(d["agent"])["name"]; hud.Truthy(agent) {
		parts = append(parts, part{c("@"+hud.Str(agent), hud.Blue, on), 3})
	}
	if mode, ok := permissionModes[tr.PermissionMode]; ok {
		parts = append(parts, part{c(mode[0], mode[1], on), 2})
	}
	if style := hud.Str(hud.Obj(d["output_style"])["name"]); style != "" && strings.ToLower(style) != "default" {
		parts = append(parts, part{c(style, hud.Dim, on), 6})
	}
	return fit(parts, c(" │ ", hud.Dim, on), width)
}

func renderLine2(st state, on bool, width int) string {
	d := st.Payload
	ctx := hud.Obj(d["context_window"])
	size := hud.F(ctx["context_window_size"])
	used := hud.F(ctx["total_input_tokens"])
	pct, ok := hud.Num(ctx["used_percentage"])
	if !ok {
		pct = 0
		if size > 0 {
			pct = used / size * 100.0
		}
	}
	val := fmt.Sprintf("%d%%", hud.Round(pct))
	if size > 0 {
		val += " (" + formatTokens(used) + "/" + formatTokens(size) + ")"
	}
	parts := []part{{c("Context", hud.Dim, on) + " " + bar(pct, 10, 70, 90, on) + " " + colorByPct(val, pct, 70, 90, on), 0}}

	cost := hud.Obj(d["cost"])
	var bits []string
	if usd := hud.F(cost["total_cost_usd"]); usd != 0 {
		bits = append(bits, formatUSD(usd, false))
	}
	if st.Period.WeeklyCostUSD > 0 {
		bits = append(bits, formatUSD(st.Period.WeeklyCostUSD, true)+" wk")
	}
	if st.Period.MonthlyCostUSD > 0 {
		bits = append(bits, formatUSD(st.Period.MonthlyCostUSD, true)+" mo")
	}
	if len(bits) > 0 {
		parts = append(parts, part{c("Cost", hud.Dim, on) + " " + c(strings.Join(bits, " · "), hud.Magenta, on), 1})
	}
	if dur := hud.F(cost["total_duration_ms"]); dur != 0 {
		parts = append(parts, part{c("Time", hud.Dim, on) + " " + formatDuration(dur/1000.0), 3})
	}
	added := hud.I(cost["total_lines_added"])
	removed := hud.I(cost["total_lines_removed"])
	if added != 0 || removed != 0 {
		parts = append(parts, part{c(fmt.Sprintf("+%d", added), hud.Green, on) + " " + c(fmt.Sprintf("−%d", removed), hud.Red, on), 4})
	}

	cache := hud.Obj(d["prompt_cache"])
	if cache["caching_observed"] == true {
		if cache["warm"] == true {
			ttl := ""
			if left := hud.F(cache["expires_at"]) - st.Now; left > 0 {
				ttl = " " + formatDuration(left)
			}
			parts = append(parts, part{c("Cache", hud.Dim, on) + " " + c("warm"+ttl, hud.Green, on), 2})
		} else if cache["warm"] == false {
			why := ""
			if causes := hud.List(hud.Obj(cache["last_miss_cause"])["causes"]); len(causes) > 0 {
				if s, ok := causes[0].(string); ok {
					why = " (" + s + ")"
				}
			}
			parts = append(parts, part{c("Cache", hud.Dim, on) + " " + c("cold"+why, hud.Yellow, on), 2})
		}
	}
	if vim := hud.Obj(d["vim"])["mode"]; hud.Truthy(vim) {
		parts = append(parts, part{c("["+hud.Str(vim)+"]", hud.Bold+hud.Blue, on), 2})
	}
	return fit(parts, c(" │ ", hud.Dim, on), width)
}

func renderLine3(st state, on bool, width int) string {
	barW := 6
	if width == 0 || width >= 90 {
		barW = 10
	}
	win := func(label string, w *window) string {
		if w == nil {
			return ""
		}
		rem := math.Max(0, math.Min(100, 100.0-w.UsedPercentage))
		out := c(label, hud.Dim, on) + " " + bar(rem, barW, 30, 15, on) + " " +
			colorByPct(fmt.Sprintf("%d%% rem", hud.Round(rem)), rem, 30, 15, on)
		if reset := formatDuration(w.ResetsAt - st.Now); reset != "" {
			out += c(" · resets "+reset, hud.Dim, on)
		}
		return out
	}
	var parts []part
	if five := win("5h", st.RateLimits.FiveHour); five != "" {
		parts = append(parts, part{five, 0})
	}
	if week := win("Weekly", st.RateLimits.SevenDay); week != "" {
		parts = append(parts, part{week, 1})
	}
	tag := "Quota"
	if spend := st.RateLimits.SpendLimit; spend != nil && len(parts) == 0 {
		tag = "Spend"
		used := math.Max(0, spend.UsedPercentage)
		text := fmt.Sprintf("%d%%", hud.Round(used))
		if spend.UsedUSD != nil && spend.LimitUSD != nil {
			text = formatUSD(*spend.UsedUSD, false) + "/" + formatUSD(*spend.LimitUSD, false)
		}
		if spend.Period != "" {
			text += " " + spend.Period
		}
		out := bar(used, barW, 70, 90, on) + " " + colorByPct(text, used, 70, 90, on)
		if reset := formatDuration(spend.ResetsAt - st.Now); reset != "" {
			out += c(" · resets "+reset, hud.Dim, on)
		}
		parts = append(parts, part{out, 0})
	}
	if len(parts) == 0 {
		return ""
	}
	line := c(tag, hud.Dim, on) + " " + fit(parts, c(" │ ", hud.Dim, on), 0)
	if st.RateLimitsSource == "cache" {
		line += " " + c("(cached)", hud.Dim, on)
	}
	if width > 0 {
		return clip(line, width)
	}
	return line
}

func render(st state, on bool, width int) string {
	var lines []string
	for _, ln := range []string{renderLine1(st, on, width), renderLine2(st, on, width), renderLine3(st, on, width)} {
		if ln != "" {
			lines = append(lines, ln)
		}
	}
	return strings.Join(lines, "\n")
}

// Statusline is `agent-statusline -claude`. Claude Code pipes its statusline JSON
// on stdin every render; this prints up to three lines. Everything it reads is
// local: no credentials and no network on the render path.
func Statusline(args []string) int {
	fs := flag.NewFlagSet("agent-statusline -claude", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "Print the collected state instead")
	noColor := fs.Bool("no-color", false, "Plain text")
	widthFlag := fs.Int("width", -1, "Fit lines to this many columns (default: $CLAUDE_HUD_WIDTH, else no limit)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	payload := readPayload()
	color := !*noColor && os.Getenv("NO_COLOR") == ""
	width := *widthFlag
	if width < 0 {
		width, _ = strconv.Atoi(os.Getenv("CLAUDE_HUD_WIDTH"))
	}

	// A crash would blank Claude's status row.
	defer func() {
		if r := recover(); r != nil {
			name := hud.Str(hud.Or(hud.Obj(payload["model"])["display_name"], "Claude"))
			fmt.Printf("[%s] statusline error: %s\n", name, reflect.TypeOf(r))
		}
	}()
	st := collect(payload, hud.Now())
	if *asJSON {
		writeJSON(os.Stdout, st)
		return 0
	}
	fmt.Println(render(st, color, width))
	return 0
}
