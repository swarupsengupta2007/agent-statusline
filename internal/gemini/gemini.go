// Package gemini renders the AGY (Antigravity CLI) statusline: from the TUI's
// state JSON on stdin, or standalone from the conversations on disk.
package gemini

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	"unicode"

	"github.com/swarupsengupta2007/agent-statusline/internal/hud"
)

const (
	defaultIntervalMS = 1000
	stepTypeUserInput = 14
	periodCostTTL     = 60.0
	defaultModel      = "gemini-3.8-flash"
)

var (
	modelRE         = regexp.MustCompile(`\b(gemini-[0-9][0-9.]*-[a-z][a-z0-9-]{0,24})\b`)
	workspaceRE     = regexp.MustCompile(`file://(/[A-Za-z0-9._/\- ]{1,256})`)
	printableRunRE  = regexp.MustCompile(`[\x20-\x7e]{12,}`)
	uuidRE          = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	nonAlnumSpaceRE = regexp.MustCompile(`[^A-Za-z0-9 ]+`)
	effortSuffixRE  = regexp.MustCompile(`(?i)\s*\((XHigh|High|Medium|Low|Minimal|Max)\)`)
	userRequestRE   = regexp.MustCompile(`(?s)<USER_REQUEST>(.*?)</USER_REQUEST>`)
)

var c = hud.Paint

// ---------------------------------------------------------------------------
// Formatting
// ---------------------------------------------------------------------------

func clip(text string, maxVis int) string {
	return hud.ClipANSI(text, maxVis, hud.Reset)
}

// colorByPct colours by how bad pct is. warn > crit means low values are the bad
// ones (a quota's percent remaining); otherwise high ones are (context used).
func colorByPct(text string, pct, warn, crit float64, on bool) string {
	var bad, worse bool
	if warn > crit {
		bad, worse = pct <= warn, pct <= crit
	} else {
		bad, worse = pct >= warn, pct >= crit
	}
	switch {
	case worse:
		return c(text, hud.Red, on)
	case bad:
		return c(text, hud.Yellow, on)
	}
	return c(text, hud.Green, on)
}

func bar(pct float64, width int, warn, crit float64, on bool) string {
	pct = math.Max(0, math.Min(100, pct))
	filled := max(0, min(width, hud.Round(pct/100.0*float64(width))))
	fill := ""
	if filled > 0 {
		fill = colorByPct(hud.Repeat("█", filled), pct, warn, crit, on)
	}
	return fill + c(hud.Repeat("░", width-filled), hud.Dim, on)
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

func formatUSD(usd float64) string {
	switch {
	case math.IsNaN(usd) || usd <= 0:
		return "$0"
	case usd < 1:
		return fmt.Sprintf("$%.3f", usd)
	case usd < 100:
		return fmt.Sprintf("$%.2f", usd)
	}
	return fmt.Sprintf("$%.0f", usd)
}

// renderPeriodCosts is the cost fragment: Cost ~$0.12 · weekly $... · monthly $...
// The first figure is this conversation; all three are API-rate estimates from
// token counts (AGY reports no dollars), hence the ~ on the session.
func renderPeriodCosts(weekly, monthly, session float64, color bool) string {
	var bits []string
	if session > 0 {
		bits = append(bits, "~"+formatUSD(session))
	}
	if weekly > 0 {
		bits = append(bits, "weekly "+formatUSD(weekly))
	}
	if monthly > 0 {
		bits = append(bits, "monthly "+formatUSD(monthly))
	}
	if len(bits) == 0 {
		return ""
	}
	return c("Cost", hud.Dim, color) + " " + c(strings.Join(bits, " · "), hud.Magenta, color)
}

// estimateCost prices tokens at public Gemini / third-party rates per 1M.
func estimateCost(model string, in, out, cache int64) float64 {
	m := strings.ToLower(model)
	var pIn, pOut, pCache float64
	switch {
	case strings.Contains(m, "pro") || strings.Contains(m, "neon") || strings.Contains(m, "carbon") || strings.Contains(m, "orchestrator"):
		pIn, pOut, pCache = 1.25, 5.00, 0.3125
	case strings.Contains(m, "claude") || strings.Contains(m, "sonnet") || strings.Contains(m, "opus"):
		pIn, pOut, pCache = 3.00, 15.00, 0.30
	case strings.Contains(m, "gpt") || strings.Contains(m, "o1") || strings.Contains(m, "o3"):
		pIn, pOut, pCache = 2.50, 10.00, 1.25
	default:
		// Gemini Flash / Hydrogen rates: $0.10 input, $0.40 output, $0.025 cache read
		pIn, pOut, pCache = 0.10, 0.40, 0.025
	}
	return (float64(max(0, in))*pIn + float64(max(0, out))*pOut + float64(max(0, cache))*pCache) / 1_000_000.0
}

type bounds struct{ weekStart, weekEnd, monthStart, monthEnd float64 }

func parseISO(s string) (float64, bool) {
	return hud.ParseISO(s, time.Local)
}

func periodBounds(quota map[string]any, now float64) bounds {
	var weekEnd float64
	found := false
	for _, qk := range []string{"gemini-weekly", "3p-weekly"} {
		q, ok := quota[qk].(map[string]any)
		if !ok {
			continue
		}
		if sec, ok := hud.Num(q["reset_in_seconds"]); ok && sec > 0 {
			weekEnd, found = now+sec, true
			break
		}
		if hud.Truthy(q["reset_time"]) {
			if t, ok := parseISO(hud.Str(q["reset_time"])); ok {
				weekEnd, found = t, true
				break
			}
		}
	}
	t := hud.Epoch(now).UTC()
	var weekStart float64
	if found {
		weekStart = weekEnd - 7*86400
	} else {
		wd := (int(t.Weekday()) + 6) % 7
		monday := time.Date(t.Year(), t.Month(), t.Day()-wd, 0, 0, 0, 0, time.UTC)
		weekStart = float64(monday.Unix())
		weekEnd = weekStart + 7*86400
	}
	month := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return bounds{weekStart, weekEnd, float64(month.Unix()), now + 1.0}
}

func ledgerPath(home string) string {
	return filepath.Join(home, "hud", "usage-ledger.json")
}

// ledgerSessionUSD is this conversation's estimate from the usage ledger (the
// --watch path has no payload).
func ledgerSessionUSD(home, cid string) float64 {
	if cid == "" {
		return 0
	}
	ledger := hud.Obj(hud.ReadJSON(ledgerPath(home)))
	entry, ok := hud.Obj(ledger["sessions"])[cid].(map[string]any)
	if !ok {
		return 0
	}
	return estimateCost(hud.Str(entry["model"]), hud.I(entry["in"]), hud.I(entry["out"]), hud.I(entry["cache"]))
}

type tokens struct{ in, out, cache int64 }

var periodCache hud.PeriodCache[[2]float64]

func cliHome(home string) string {
	return filepath.Join(home, "antigravity-cli")
}

// sumPeriodCosts sums estimated USD across local conversations into week/month
// windows, recording the active conversation in the ledger first.
func sumPeriodCosts(home, activeCID string, active tokens, activeModel string, b bounds, now float64) [2]float64 {
	earliest := math.Min(b.weekStart, b.monthStart)

	ledger := hud.Obj(hud.ReadJSON(ledgerPath(home)))
	sessions, ok := ledger["sessions"].(map[string]any)
	if !ok {
		sessions = map[string]any{}
		ledger["sessions"] = sessions
	}
	if activeCID != "" && (active.in > 0 || active.out > 0) {
		model := activeModel
		if model == "" {
			model = defaultModel
		}
		sessions[activeCID] = map[string]any{
			"in": float64(active.in), "out": float64(active.out), "cache": float64(active.cache),
			"model": model, "updated_at": now,
		}
		if raw, err := json.Marshal(ledger); err == nil {
			_ = hud.AtomicWrite(ledgerPath(home), raw)
		}
	}

	dbs, _ := filepath.Glob(filepath.Join(cliHome(home), "conversations", "*.db"))
	sort.Strings(dbs)
	var weekly, monthly float64
	for _, db := range dbs {
		fi, err := os.Stat(db)
		if err != nil {
			continue
		}
		mtime := hud.Mtime(fi)
		if mtime < earliest {
			continue
		}
		cid := strings.TrimSuffix(filepath.Base(db), ".db")
		var cost float64
		if sinfo, ok := sessions[cid].(map[string]any); ok {
			model := hud.Str(hud.Or(sinfo["model"], activeModel, defaultModel))
			cost = estimateCost(model, hud.I(sinfo["in"]), hud.I(sinfo["out"]), hud.I(sinfo["cache"]))
		} else {
			est, model, ok := estimateFromDB(db)
			if !ok {
				continue
			}
			in := int64(float64(est) * 0.8)
			out := int64(float64(est) * 0.2)
			cost = estimateCost(model, in, out, in/2)
		}
		if b.weekStart <= mtime && mtime < b.weekEnd {
			weekly += cost
		}
		if b.monthStart <= mtime && mtime < b.monthEnd {
			monthly += cost
		}
	}
	return [2]float64{weekly, monthly}
}

// estimateFromDB guesses a conversation's token volume from its steps, for a
// conversation the ledger has never seen.
func estimateFromDB(path string) (est int64, model string, ok bool) {
	db := hud.OpenRO(path, 250)
	if db == nil {
		return 0, "", false
	}
	defer db.Close()
	model = defaultModel
	blobs, err := queryBlobs(db, `select data from gen_metadata order by idx desc limit 4`)
	var steps, payloadBytes int64
	if err == nil {
		err = db.QueryRow(`select count(*) from steps`).Scan(&steps)
	}
	if err == nil {
		err = db.QueryRow(`select coalesce(sum(length(step_payload)), 0) from steps`).Scan(&payloadBytes)
	}
	if err != nil {
		return 0, model, true
	}
	if m := extractModelFromGenMetadata(blobs); m != "" {
		model = m
	}
	return max(steps*2000, payloadBytes/4), model, true
}

func queryBlobs(db *sql.DB, query string) ([][]byte, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return out, err
		}
		if b, ok := v.([]byte); ok {
			out = append(out, bytes.Clone(b))
		}
	}
	return out, rows.Err()
}

func getPeriodCosts(home, cid string, active tokens, model string, b bounds, now float64) [2]float64 {
	key := fmt.Sprintf("%s|%d|%d|%.0f|%.0f", cid, active.in, active.out, b.weekStart, b.monthStart)
	mono := float64(time.Now().UnixNano()) / 1e9
	return periodCache.Get(key, mono, periodCostTTL, func() [2]float64 {
		return sumPeriodCosts(home, cid, active, model, b, now)
	})
}

func cleanModelName(name string) string {
	if name == "" {
		return "AGY"
	}
	return strings.TrimSpace(effortSuffixRE.ReplaceAllString(name, ""))
}

// modelEffort reads model.effort, else the "(High)" suffix cleanModelName strips.
func modelEffort(modelObj any, rawModel string) string {
	if m, ok := modelObj.(map[string]any); ok && hud.Truthy(m["effort"]) {
		return strings.ToLower(hud.Str(m["effort"]))
	}
	if m := effortSuffixRE.FindStringSubmatch(rawModel); m != nil {
		return strings.ToLower(m[1])
	}
	return ""
}

// promptFromTranscript extracts the opening user prompt and session start.
func promptFromTranscript(path string) (string, float64) {
	var first []byte
	hud.EachLine(path, 0, func(line []byte) bool {
		first = line
		return false
	})
	var d map[string]any
	if len(first) == 0 || json.Unmarshal(bytes.ToValidUTF8(first, nil), &d) != nil {
		return "", 0
	}
	content, ok := d["content"].(string)
	if !ok {
		return "", 0
	}
	raw := content
	if m := userRequestRE.FindStringSubmatch(content); m != nil {
		raw = m[1]
	}
	prompt := strings.Join(strings.Fields(raw), " ")
	var start float64
	if ts := hud.Str(d["created_at"]); ts != "" {
		start, _ = parseISO(ts)
	}
	return prompt, start
}

// ---------------------------------------------------------------------------
// Render from State JSON (AGY TUI piped payload)
// ---------------------------------------------------------------------------

func summaryTitle(home, cid string) string {
	db := hud.OpenRO(filepath.Join(cliHome(home), "conversation_summaries.db"), 250)
	if db == nil {
		return ""
	}
	defer db.Close()
	var title sql.NullString
	_ = db.QueryRow(`select title from conversation_summaries where conversation_id=?`, cid).Scan(&title)
	return title.String
}

var agentStates = map[string][2]string{
	"thinking":     {hud.Cyan, "● thinking"},
	"tool_use":     {hud.Magenta, "● tool_use"},
	"working":      {hud.Yellow, "● working"},
	"initializing": {hud.Cyan, "● init"},
	"idle":         {hud.Green, "● idle"},
}

func capitalize(s string) string {
	r := []rune(strings.ToLower(s))
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

func renderFromState(raw []byte, home string, color bool, width int, now float64) string {
	d := hud.ParseObject(raw)
	sep := c(" │ ", hud.Dim, color)

	// --- Line 1: Identity & Session ---
	modelAny := hud.Or(d["model"], map[string]any{})
	var rawModel string
	if m, ok := modelAny.(map[string]any); ok {
		rawModel = hud.Str(hud.Or(m["display_name"], m["id"], m["name"], d["model_name"], "AGY"))
	} else {
		rawModel = hud.Str(hud.Or(modelAny, d["model_name"], "AGY"))
	}
	head := c("["+cleanModelName(rawModel)+"]", hud.Bold+hud.Cyan, color)
	if effort := modelEffort(modelAny, rawModel); effort != "" {
		head += " " + c(effort, hud.Magenta, color)
	}
	parts1 := []string{head}

	wsAny := hud.Or(d["workspace"], map[string]any{})
	var cwd string
	if ws, ok := wsAny.(map[string]any); ok {
		cwd = hud.Str(hud.Or(ws["current_dir"], ws["project_dir"], d["cwd"], ""))
	} else {
		cwd = hud.Str(hud.Or(wsAny, d["cwd"], ""))
	}
	if wsName := hud.Basename(cwd); wsName != "" {
		vcs := hud.Obj(d["vcs"])
		if branch := hud.Str(vcs["branch"]); branch != "" {
			dirty := ""
			if hud.Truthy(vcs["dirty"]) {
				dirty = "*"
			}
			parts1 = append(parts1, c(wsName, hud.Yellow, color)+" "+c("("+branch+dirty+")", hud.Magenta, color))
		} else {
			parts1 = append(parts1, c(wsName, hud.Yellow, color))
		}
	}

	// Title / prompt discovery
	title := ""
	var sessionStart float64
	cid := hud.Str(hud.Or(d["conversation_id"], d["session_id"], ""))
	if tp := hud.Str(d["transcript_path"]); tp != "" {
		title, sessionStart = promptFromTranscript(tp)
	}
	if title == "" && cid != "" {
		title = summaryTitle(home, cid)
	}
	if title != "" {
		parts1 = append(parts1, c(hud.Shorten(title, 38), hud.Dim, color))
	}

	agentState := hud.Str(hud.Or(d["agent_state"], "idle"))
	st, ok := agentStates[agentState]
	if !ok {
		st = [2]string{hud.Green, "● " + agentState}
	}
	parts1 = append(parts1, c(st[1], st[0], color))
	line1 := strings.Join(parts1, sep)

	// --- Line 2: Context Window & Turn Details ---
	ctx := hud.Obj(d["context_window"])
	totIn := hud.F(ctx["total_input_tokens"])
	totOut := hud.F(ctx["total_output_tokens"])
	totUsed := totIn + totOut
	ctxSize := 1048576.0
	if hud.Truthy(ctx["context_window_size"]) {
		ctxSize = hud.F(ctx["context_window_size"])
	}
	usedPct := hud.F(ctx["used_percentage"])
	if ctx["used_percentage"] == nil && ctxSize > 0 {
		usedPct = totUsed / ctxSize * 100.0
	}
	ctxVal := fmt.Sprintf("%d%%", hud.Round(usedPct))
	if ctxSize > 0 {
		ctxVal += " (" + hud.FormatTokens(totUsed) + "/" + hud.FormatTokens(ctxSize) + ")"
	}
	parts2 := []string{c("Context", hud.Dim, color) + " " + bar(usedPct, 10, 70, 90, color) + " " + colorByPct(ctxVal, usedPct, 70, 90, color)}

	quota := hud.Obj(d["quota"])
	cacheTok := hud.I(hud.Obj(ctx["current_usage"])["cache_read_input_tokens"])
	b := periodBounds(quota, now)

	// In place of In / Out / Cache: cost weekly & monthly
	active := tokens{int64(totIn), int64(totOut), cacheTok}
	costs := getPeriodCosts(home, cid, active, rawModel, b, now)
	// Same estimate the ledger records for this conversation, so the session
	// figure and the weekly / monthly sums agree.
	session := estimateCost(rawModel, active.in, active.out, active.cache)
	if s := renderPeriodCosts(costs[0], costs[1], session, color); s != "" {
		parts2 = append(parts2, s)
	}
	if sessionStart != 0 {
		if dur := formatDuration(now - sessionStart); dur != "" {
			parts2 = append(parts2, c("Time", hud.Dim, color)+" "+c(dur, hud.Dim, color))
		}
	}
	if tasks := hud.I(d["task_count"]); tasks > 0 {
		parts2 = append(parts2, c("Tasks", hud.Dim, color)+" "+c(strconv.FormatInt(tasks, 10), hud.Cyan, color))
	}
	if arts := hud.I(d["artifact_count"]); arts > 0 {
		parts2 = append(parts2, c("Artifacts", hud.Dim, color)+" "+c(strconv.FormatInt(arts, 10), hud.Magenta, color))
	}
	if mode := hud.Str(d["execution_mode"]); mode != "" {
		parts2 = append(parts2, c(capitalize(mode), hud.Dim, color))
	}
	if vim := hud.Obj(d["vim"])["mode"]; hud.Truthy(vim) {
		parts2 = append(parts2, c("["+hud.Str(vim)+"]", hud.Bold+hud.Blue, color))
	}
	line2 := strings.Join(parts2, sep)

	// --- Line 3: Quota & Resets (5h and Weekly) ---
	line3 := renderQuota(raw, quota, rawModel, color, width, now)
	if line3 == "" {
		line3 = c("Quota", hud.Dim, color) + " " + c("n/a", hud.Dim, color)
	}
	lines := []string{line1, line2, line3}
	if width > 0 {
		for i := range lines {
			lines[i] = clip(lines[i], width)
		}
	}
	return strings.Join(lines, "\n")
}

// isGeminiModel distinguishes Google/AGY first-party models (including Gemini 4
// codenames and Orchestrator) from third-party models so the matching quota
// pool (gemini-* vs 3p-*) is selected.
func isGeminiModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "gemini") ||
		strings.Contains(m, "flash") ||
		strings.Contains(m, "pro") ||
		strings.Contains(m, "orchestrator") ||
		strings.Contains(m, "neon") ||
		strings.Contains(m, "carbon") ||
		strings.Contains(m, "hydrogen") ||
		strings.Contains(m, "argon")
}

func renderQuota(raw []byte, quota map[string]any, rawModel string, color bool, width int, now float64) string {
	if len(quota) == 0 {
		return ""
	}
	// Document order: the fallback picks below have always taken the first match.
	var doc struct {
		Quota json.RawMessage `json:"quota"`
	}
	_ = json.Unmarshal(raw, &doc)
	order := hud.KeyOrder(doc.Quota)

	gem := isGeminiModel(rawModel)
	pref5h := []string{"3p-5h", "gemini-5h"}
	prefWeek := []string{"3p-weekly", "gemini-weekly"}
	if gem {
		pref5h = []string{"gemini-5h", "3p-5h"}
		prefWeek = []string{"gemini-weekly", "3p-weekly"}
	}
	pick := func(pref []string, needle string) string {
		for _, k := range pref {
			if _, ok := quota[k].(map[string]any); ok {
				return k
			}
		}
		for _, k := range order {
			if _, ok := quota[k].(map[string]any); ok && strings.Contains(strings.ToLower(k), needle) {
				return k
			}
		}
		return ""
	}
	k5h, kWeek := pick(pref5h, "5h"), pick(prefWeek, "week")

	bWidth := 8
	if width == 0 || width >= 85 || k5h == "" || kWeek == "" {
		bWidth = 10
	}
	bucket := func(label string, q any) string {
		qval, ok := q.(map[string]any)
		if !ok {
			return ""
		}
		frac, ok := hud.Num(qval["remaining_fraction"])
		if !ok {
			return ""
		}
		rem := math.Max(0, math.Min(100, frac*100.0))
		resetSec, hasReset := hud.Num(qval["reset_in_seconds"])
		if (!hasReset || resetSec <= 0) && hud.Truthy(qval["reset_time"]) {
			if t, ok := parseISO(hud.Str(qval["reset_time"])); ok && t-now > 0 {
				resetSec = t - now
			}
		}
		resetStr := ""
		if resetSec > 0 {
			resetStr = " · resets " + formatDuration(resetSec)
		}
		code := hud.Red
		if rem > 30 {
			code = hud.Green
		} else if rem > 15 {
			code = hud.Yellow
		}
		lbl := ""
		if label != "" {
			lbl = c(label, hud.Dim, color) + " "
		}
		return lbl + bar(rem, bWidth, 30, 15, color) + " " + c(fmt.Sprintf("%d%% rem", hud.Round(rem)), code, color) + c(resetStr, hud.Dim, color)
	}

	var parts []string
	add := func(s string) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	switch {
	case k5h != "" && kWeek != "" && k5h != kWeek:
		add(bucket("5h", quota[k5h]))
		add(bucket("Weekly", quota[kWeek]))
	case k5h != "":
		add(bucket("5h", quota[k5h]))
	case kWeek != "":
		add(bucket("Weekly", quota[kWeek]))
	default:
		for _, k := range order {
			name := capitalize(strings.ReplaceAll(strings.ReplaceAll(k, "gemini-", ""), "3p-", ""))
			if s := bucket(name, quota[k]); s != "" {
				add(s)
				break
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return c("Quota", hud.Dim, color) + " " + strings.Join(parts, c(" │ ", hud.Dim, color))
}

// ---------------------------------------------------------------------------
// Offline Disk Inspection (for --once and --watch)
// ---------------------------------------------------------------------------

func agyRunning() bool {
	running := false
	hud.ProcFiles("comm", func(_ int, comm []byte) {
		running = running || strings.TrimSpace(string(comm)) == "agy"
	})
	return running
}

type summary struct {
	title string
	steps int64
}

func readSummary(home, cid string) summary {
	db := hud.OpenRO(filepath.Join(cliHome(home), "conversation_summaries.db"), 250)
	if db == nil {
		return summary{}
	}
	defer db.Close()
	var title sql.NullString
	var steps sql.NullInt64
	_ = db.QueryRow(`select title, step_count from conversation_summaries where conversation_id=?`, cid).Scan(&title, &steps)
	return summary{title.String, steps.Int64}
}

// framingPrefix strips what sits in front of a prompt in a step payload: a run
// of non-alphanumerics, or one stray lowercase byte glued to the first capital.
func stripFraming(s string) string {
	i := 0
	for i < len(s) && !isAlnum(s[i]) {
		i++
	}
	if i > 0 {
		return s[i:]
	}
	if len(s) > 1 && s[0] >= 'a' && s[0] <= 'z' && s[1] >= 'A' && s[1] <= 'Z' {
		return s[1:]
	}
	return s
}

func isAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func deriveTitle(path string) string {
	db := hud.OpenRO(path, 250)
	if db == nil {
		return ""
	}
	defer db.Close()
	var payload []byte
	if db.QueryRow(`select step_payload from steps where step_type=? order by idx limit 1`, stepTypeUserInput).Scan(&payload) != nil {
		return ""
	}
	for _, run := range printableRunRE.FindAll(payload, -1) {
		text := stripFraming(strings.TrimSpace(string(run)))
		if len(text) < 20 {
			continue
		}
		residue := strings.TrimSpace(nonAlnumSpaceRE.ReplaceAllString(uuidRE.ReplaceAllString(text, ""), ""))
		if len(residue) < 12 {
			continue
		}
		return text
	}
	return ""
}

type convFacts struct {
	model, workspace string
	steps            int64
}

// pbWalk iterates top-level fields of a protobuf wire-format message and returns
// true iff the entire slice decoded cleanly with no truncated or invalid tags.
func pbWalk(b []byte, fn func(fieldNum uint64, wireType byte, val []byte)) bool {
	if len(b) == 0 {
		return false
	}
	i := 0
	for i < len(b) {
		tag, n := binary.Uvarint(b[i:])
		if n <= 0 {
			return false
		}
		i += n
		fnum := tag >> 3
		wtype := byte(tag & 7)
		if fnum == 0 {
			return false
		}
		switch wtype {
		case 0:
			_, vn := binary.Uvarint(b[i:])
			if vn <= 0 {
				return false
			}
			if fn != nil {
				fn(fnum, wtype, b[i:i+vn])
			}
			i += vn
		case 1:
			if i+8 > len(b) {
				return false
			}
			if fn != nil {
				fn(fnum, wtype, b[i:i+8])
			}
			i += 8
		case 2:
			ln, lnN := binary.Uvarint(b[i:])
			if lnN <= 0 || ln > uint64(len(b)-(i+lnN)) {
				return false
			}
			i += lnN
			end := i + int(ln)
			if fn != nil {
				fn(fnum, wtype, b[i:end])
			}
			i = end
		case 5:
			if i+4 > len(b) {
				return false
			}
			if fn != nil {
				fn(fnum, wtype, b[i:i+4])
			}
			i += 4
		default:
			return false
		}
	}
	return true
}

func printableModelString(b []byte) (string, bool) {
	if len(b) == 0 || len(b) > 128 {
		return "", false
	}
	for _, c := range b {
		if c < 0x20 || c >= 0x7f {
			return "", false
		}
	}
	s := strings.TrimSpace(string(b))
	return s, s != ""
}

// pbModelFromGenMetadata reads the model name out of AGY's gen_metadata
// protobuf without scanning embedded prompt/subagent text:
//   - field 3 -> field 28: CLI model slug with effort (e.g. "gemini-4-neon-high")
//   - field 1 -> field 21: model display name (e.g. "Gemini 4 Neon (High)")
//   - field 1 -> field 19: canonical model id (e.g. "gemini-4-neon")
func pbModelFromGenMetadata(blob []byte) (string, bool) {
	var f1, f3 []byte
	ok := pbWalk(blob, func(fieldNum uint64, wireType byte, val []byte) {
		if wireType != 2 {
			return
		}
		switch fieldNum {
		case 1:
			f1 = val
		case 3:
			f3 = val
		}
	})
	if !ok {
		return "", false
	}
	if len(f3) > 0 {
		var slug string
		if pbWalk(f3, func(fieldNum uint64, wireType byte, val []byte) {
			if fieldNum == 28 && wireType == 2 {
				if s, valid := printableModelString(val); valid {
					slug = s
				}
			}
		}) && slug != "" {
			return slug, true
		}
	}
	if len(f1) > 0 {
		var displayName, canonicalID string
		if pbWalk(f1, func(fieldNum uint64, wireType byte, val []byte) {
			if wireType != 2 {
				return
			}
			switch fieldNum {
			case 21:
				if s, valid := printableModelString(val); valid {
					displayName = s
				}
			case 19:
				if s, valid := printableModelString(val); valid {
					canonicalID = s
				}
			}
		}) {
			if displayName != "" {
				return displayName, true
			}
			if canonicalID != "" {
				return canonicalID, true
			}
		}
	}
	return "", false
}

func extractModelFromGenMetadata(blobs [][]byte) string {
	for _, b := range blobs {
		if m, ok := pbModelFromGenMetadata(b); ok && m != "" {
			return m
		}
	}
	// Fallback for non-protobuf blobs or older/synthetic fixtures.
	for _, b := range blobs {
		if hits := modelRE.FindAll(b, -1); len(hits) > 0 {
			best := ""
			for _, h := range hits {
				if len(h) > len(best) {
					best = string(h)
				}
			}
			return best
		}
	}
	return ""
}

func modelFromSettings(home string) string {
	cfg := hud.Obj(hud.ReadJSON(filepath.Join(cliHome(home), "settings.json")))
	return strings.TrimSpace(hud.Str(cfg["model"]))
}

func conversationFacts(path string) convFacts {
	var f convFacts
	db := hud.OpenRO(path, 250)
	if db == nil {
		return f
	}
	defer db.Close()
	blobs, _ := queryBlobs(db, `select "data" from "gen_metadata" order by idx desc limit 4`)
	f.model = extractModelFromGenMetadata(blobs)
	blobs, _ = queryBlobs(db, `select "data" from "trajectory_metadata_blob" order by rowid limit 1`)
	for _, b := range blobs {
		if hits := workspaceRE.FindAllSubmatch(b, -1); len(hits) > 0 {
			best := string(hits[0][1])
			for _, h := range hits[1:] {
				if len(h[1]) < len(best) {
					best = string(h[1])
				}
			}
			f.workspace = strings.TrimRight(best, "/")
			break
		}
	}
	_ = db.QueryRow(`select count(*) from steps`).Scan(&f.steps)
	return f
}

type diskSnap struct {
	ConversationID  string   `json:"conversationId"`
	Model           *string  `json:"model"`
	Workspace       *string  `json:"workspace"`
	Title           string   `json:"title"`
	Steps           int64    `json:"steps"`
	IdleSeconds     float64  `json:"idleSeconds"`
	LastModified    float64  `json:"lastModified"`
	HasPresenceLock bool     `json:"hasPresenceLock"`
	Live            bool     `json:"live"`
	StartTimeEpoch  *float64 `json:"startTimeEpoch"`
	TranscriptPath  *string  `json:"transcriptPath"`
}

func liveWindow() float64 {
	if f, err := strconv.ParseFloat(os.Getenv("AGY_HUD_LIVE_WINDOW"), 64); err == nil {
		return f
	}
	return 120
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func collectDisk(home, cwd string, now float64) *diskSnap {
	dbs, _ := filepath.Glob(filepath.Join(cliHome(home), "conversations", "*.db"))
	type candidate struct {
		path  string
		mtime float64
	}
	var cands []candidate
	for _, p := range dbs {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			cands = append(cands, candidate{p, hud.Mtime(fi)})
		}
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].mtime > cands[j].mtime })
	limit := 1
	if cwd != "" {
		limit = 8
	}
	var chosen *candidate
	var f convFacts
	for i := range cands[:min(limit, len(cands))] {
		f = conversationFacts(cands[i].path)
		if cwd != "" && f.workspace != cwd {
			continue
		}
		chosen = &cands[i]
		break
	}
	if chosen == nil {
		return nil
	}
	cid := strings.TrimSuffix(filepath.Base(chosen.path), ".db")
	sum := readSummary(home, cid)
	idle := now - chosen.mtime

	transcript := filepath.Join(cliHome(home), "brain", cid, ".system_generated", "logs", "transcript.jsonl")
	tPrompt, tEpoch := "", 0.0
	hasTranscript := false
	if fi, err := os.Stat(transcript); err == nil && fi.Mode().IsRegular() {
		hasTranscript = true
		tPrompt, tEpoch = promptFromTranscript(transcript)
	}
	title := sum.title
	if title == "" {
		title = tPrompt
	}
	if title == "" {
		title = deriveTitle(chosen.path)
	}
	steps := sum.steps
	if steps == 0 {
		steps = f.steps
	}
	model := f.model
	if model == "" {
		model = modelFromSettings(home)
	}
	_, lockErr := os.Lstat(filepath.Join(cliHome(home), "presence", cid+".lock"))
	snap := &diskSnap{
		ConversationID: cid, Model: strPtr(model), Workspace: strPtr(f.workspace),
		Title: title, Steps: steps, IdleSeconds: idle, LastModified: chosen.mtime,
		HasPresenceLock: lockErr == nil,
		Live:            idle <= liveWindow() && agyRunning(),
	}
	if tEpoch != 0 {
		snap.StartTimeEpoch = &tEpoch
	}
	if hasTranscript {
		snap.TranscriptPath = &transcript
	}
	return snap
}

func renderDiskSnap(snap *diskSnap, home string, color bool, width int, now float64) string {
	if snap == nil {
		return c("no AGY conversation", hud.Dim, color)
	}
	sep := c(" │ ", hud.Dim, color)
	rawModel := ""
	if snap.Model != nil {
		rawModel = strings.TrimSpace(*snap.Model)
	}
	var head string
	if rawModel == "" || strings.EqualFold(rawModel, "agy") {
		head = c("[AGY]", hud.Bold+hud.Cyan, color)
	} else {
		head = c("[AGY "+cleanModelName(rawModel)+"]", hud.Bold+hud.Cyan, color)
		if effort := modelEffort(nil, rawModel); effort != "" {
			head += " " + c(effort, hud.Magenta, color)
		}
	}
	parts1 := []string{head}
	if snap.Workspace != nil {
		name := hud.Basename(*snap.Workspace)
		if name == "" {
			name = *snap.Workspace
		}
		parts1 = append(parts1, c(name, hud.Yellow, color))
	}
	if snap.Title != "" {
		parts1 = append(parts1, c(hud.Shorten(snap.Title, 38), hud.Dim, color))
	}
	if snap.Live {
		parts1 = append(parts1, c("● live", hud.Green, color))
	} else {
		parts1 = append(parts1, c("○ idle "+formatDuration(snap.IdleSeconds), hud.Dim, color))
	}
	lines := []string{strings.Join(parts1, sep)}

	// Line 2: Steps / Cost / Duration
	var parts2 []string
	if snap.Steps != 0 {
		parts2 = append(parts2, c("Steps", hud.Dim, color)+" "+c(strconv.FormatInt(snap.Steps, 10), hud.Magenta, color))
	}
	b := periodBounds(nil, now)
	costs := getPeriodCosts(home, snap.ConversationID, tokens{}, rawModel, b, now)
	if s := renderPeriodCosts(costs[0], costs[1], ledgerSessionUSD(home, snap.ConversationID), color); s != "" {
		parts2 = append(parts2, s)
	}
	if snap.StartTimeEpoch != nil {
		if dur := formatDuration(now - *snap.StartTimeEpoch); dur != "" {
			parts2 = append(parts2, c("Time", hud.Dim, color)+" "+c(dur, hud.Dim, color))
		}
	}
	if len(parts2) > 0 {
		lines = append(lines, strings.Join(parts2, sep))
	}

	cached := ""
	if raw, err := os.ReadFile(filepath.Join(home, "hud", "tui-quota.line")); err == nil {
		cached = strings.TrimSpace(string(raw))
	}
	if cached == "" || strings.TrimSpace(hud.StripANSI(cached)) == "Quota n/a" {
		cached = c("Quota", hud.Dim, color) + " " + c("n/a", hud.Dim, color)
	}
	lines = append(lines, cached)
	if width > 0 {
		for i := range lines {
			lines[i] = clip(lines[i], width)
		}
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// TUI adapter
// ---------------------------------------------------------------------------

// adapt applies what AGY's status row needs: at most three non-empty lines, the
// last quota line standing in when a render has none, and that line saved for
// the standalone strip.
func adapt(home, rendered string) string {
	lines := hud.TakeLines(rendered)
	if len(lines) > 3 {
		lines = lines[:3]
	}
	cachePath := filepath.Join(home, "hud", "tui-quota.line")
	isQuotaNA := func(s string) bool {
		return strings.TrimSpace(hud.StripANSI(s)) == "Quota n/a"
	}
	quotaNA := len(lines) >= 3 && isQuotaNA(lines[2])
	if len(lines) == 2 || quotaNA {
		if raw, err := os.ReadFile(cachePath); err == nil {
			if cached := strings.TrimRight(string(raw), "\n"); cached != "" && !isQuotaNA(cached) {
				if len(lines) == 2 {
					lines = append(lines, cached)
				} else {
					lines[2] = cached
				}
				quotaNA = false
			}
		}
	}
	if len(lines) >= 3 && lines[2] != "" && !quotaNA {
		_ = os.MkdirAll(filepath.Dir(cachePath), 0o777)
		data := []byte(lines[2] + "\n")
		_ = os.WriteFile(cachePath, data, 0o666)
		_ = os.WriteFile(filepath.Join(home, "hud", "tui-usage.line"), data, 0o666)
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// Main CLI Entrypoint
// ---------------------------------------------------------------------------

func writeJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// Main is `agent-statusline -gemini`.
func Main(args []string) int {
	fs := flag.NewFlagSet("agent-statusline -gemini", flag.ContinueOnError)
	useStdin := fs.Bool("stdin", false, "Read state JSON from stdin")
	tui := fs.Bool("tui", false, "AGY's status row: --stdin, at most 3 lines, cached quota")
	var watch bool
	fs.BoolVar(&watch, "watch", false, "Live refresh")
	fs.BoolVar(&watch, "w", false, "Live refresh")
	asJSON := fs.Bool("json", false, "Machine-readable output")
	cwd := fs.String("cwd", "", "Filter conversation for workspace")
	homeFlag := fs.String("gemini-home", "", "Override ~/.gemini")
	interval := fs.Int("interval", defaultIntervalMS, "Watch interval (ms)")
	noColor := fs.Bool("no-color", false, "Disable ANSI colors")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	home := os.Getenv("GEMINI_HOME")
	if home == "" {
		home = filepath.Join(hud.Home(), ".gemini")
	}
	if *homeFlag != "" {
		home = hud.ExpandUser(*homeFlag)
	}
	stdoutTTY := hud.IsTTY(1) && !*tui
	color := !*noColor && (stdoutTTY ||
		os.Getenv("AGY_HUD_FORCE_COLOR") != "" ||
		os.Getenv("FORCE_COLOR") != "" ||
		os.Getenv("GROK_HUD_FORCE_COLOR") != "")

	emit := func(text string) {
		if *tui {
			text = adapt(home, text)
		}
		fmt.Println(text)
	}

	var stdin []byte
	if *useStdin || *tui {
		stdin, _ = io.ReadAll(os.Stdin)
	} else if !hud.IsTTY(0) && hud.StdinReady(0) {
		stdin, _ = io.ReadAll(os.Stdin)
	}
	now := hud.Now()
	if len(bytes.TrimSpace(stdin)) > 0 && !watch {
		if *asJSON {
			writeJSON(map[string]any{"generatedAt": now, "state": hud.ParseObject(stdin)})
			return 0
		}
		// Width clipping: prefer payload terminal_width, fallback to the terminal.
		width := int(hud.F(hud.ParseObject(stdin)["terminal_width"]))
		if width <= 0 {
			width = hud.ShutilCols()
		}
		emit(renderFromState(stdin, home, color, width, now))
		return 0
	}

	// Standalone mode: inspect disk
	if *asJSON {
		writeJSON(map[string]any{"generatedAt": now, "session": collectDisk(home, *cwd, now)})
		return 0
	}
	if watch {
		return watchLoop(home, *cwd, *interval, color)
	}
	width := 0
	if stdoutTTY {
		width = hud.ShutilCols()
	}
	emit(renderDiskSnap(collectDisk(home, *cwd, now), home, color, width, now))
	return 0
}

func watchLoop(home, cwd string, intervalMS int, color bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	interval := time.Duration(math.Max(0.2, float64(intervalMS)/1000.0) * float64(time.Second))
	paneRows, _ := strconv.Atoi(os.Getenv("AGY_HUD_PANE_ROWS"))
	prev := ""
	for {
		now := hud.Now()
		text := renderDiskSnap(collectDisk(home, cwd, now), home, color, hud.ShutilCols(), now)
		if text != prev {
			if paneRows > 1 {
				fmt.Printf("\x1b[H\x1b[2J\x1b[%d;1H\x1b[2K%s", paneRows, text)
			} else {
				fmt.Print("\x1b[H\x1b[2K" + text)
			}
			prev = text
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(interval):
		}
	}
}
