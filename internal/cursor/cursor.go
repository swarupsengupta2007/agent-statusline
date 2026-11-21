// Package cursor renders the Cursor CLI status line: model, directory, VCS,
// context usage, session cost and monthly quota. Quota and cost come from the
// dashboard API, fetched by a detached re-run of this binary and cached on disk,
// so the render path itself never touches the network.
package cursor

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/swarupsengupta2007/configs/platform/statusline/internal/hud"
)

const (
	reset   = hud.Reset
	dim     = "\x1b[90m"
	cyan    = hud.Cyan
	bold    = hud.Bold
	green   = hud.Green
	yellow  = hud.Yellow
	red     = hud.Red
	magenta = hud.Magenta
	blue    = hud.Blue

	eventsPageSize = 100
	eventsMaxPages = 20
	httpTimeout    = 8 * time.Second
	vcsTimeout     = 2 * time.Second
)

// Vars so the tests can point the refresh at a local server.
var (
	quotaURL  = "https://cursor.com/api/usage-summary"
	eventsURL = "https://cursor.com/api/dashboard/get-filtered-usage-events"
)

type paths struct {
	auth, cliConfig, quotaCache, quotaLock, costCache, costLock string
	quotaMaxAge, costMaxAge                                     int64
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func envInt(name string, def int64) int64 {
	if n, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil {
		return n
	}
	return def
}

func resolvePaths() paths {
	h := hud.Home()
	d := filepath.Join(h, ".cursor")
	return paths{
		auth:        envOr("CURSOR_AUTH_FILE", filepath.Join(h, ".config/cursor/auth.json")),
		cliConfig:   envOr("CURSOR_CLI_CONFIG", filepath.Join(d, "cli-config.json")),
		quotaCache:  envOr("CURSOR_QUOTA_CACHE", filepath.Join(d, "usage-cache.json")),
		quotaLock:   envOr("CURSOR_QUOTA_LOCK", filepath.Join(d, "usage-cache.lock")),
		quotaMaxAge: envInt("CURSOR_QUOTA_MAX_AGE", 300),
		// The payload has no cost, but every usage event the dashboard lists
		// carries the conversationId the payload calls session_id, plus what it
		// was charged.
		costCache:  envOr("CURSOR_SESSION_COST_CACHE", filepath.Join(d, "session-cost-cache.json")),
		costLock:   envOr("CURSOR_SESSION_COST_LOCK", filepath.Join(d, "session-cost-cache.lock")),
		costMaxAge: envInt("CURSOR_SESSION_COST_MAX_AGE", 60),
	}
}

func nowSec() int64 {
	return int64(hud.Now())
}

// ---------------------------------------------------------------------------
// Dashboard API
// ---------------------------------------------------------------------------

// sessionCookie builds the dashboard cookie from the CLI's access token.
func sessionCookie(authFile string) string {
	token, _ := hud.Obj(hud.ReadJSON(authFile))["accessToken"].(string)
	if token == "" {
		return ""
	}
	seg := strings.Split(strings.TrimSpace(token), ".")
	if len(seg) < 2 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(seg[1], "="))
	if err != nil {
		return ""
	}
	sub := hud.Str(hud.ParseObject(raw)["sub"])
	if sub == "" {
		return ""
	}
	return "WorkosCursorSessionToken=" + sub + "::" + token
}

var httpClient = &http.Client{
	Timeout: httpTimeout,
	// A redirect from these endpoints means the session is no good.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func dashboardCall(method, url, cookie string, body []byte) ([]byte, bool) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Header.Set("Origin", "https://cursor.com")
	req.Header.Set("Referer", "https://cursor.com/dashboard?tab=usage")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false
	}
	data, err := io.ReadAll(resp.Body)
	return data, err == nil
}

// tryLock takes a non-blocking lock for the life of the process.
func tryLock(path string) bool {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o666)
	if err != nil {
		return false
	}
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil
}

func writePrivate(path string, v any) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*") // 0600
	if err != nil {
		return
	}
	_, err = f.Write(append(raw, '\n'))
	if cerr := f.Close(); err != nil || cerr != nil {
		_ = os.Remove(f.Name())
		return
	}
	if os.Rename(f.Name(), path) != nil {
		_ = os.Remove(f.Name())
	}
}

var usedPctRE = regexp.MustCompile(`used ([0-9]+)%`)

// poolUsed prefers the percentage in the dashboard's own message, which is what
// the user sees there; otherwise the raw figure, with anything above zero
// showing as at least 1.
func poolUsed(message, pct any) any {
	if m := usedPctRE.FindStringSubmatch(hud.Str(message)); m != nil {
		n, _ := strconv.ParseFloat(m[1], 64)
		return n
	}
	f, ok := hud.Num(pct)
	switch {
	case !ok:
		return nil
	case f == 0:
		return 0.0
	case f < 1:
		return 1.0
	}
	return math.Floor(f)
}

// quotaFromSummary shapes a usage-summary response into the cache file.
func quotaFromSummary(raw []byte, now int64) map[string]any {
	body := hud.ParseObject(raw)
	plan, ok := hud.Obj(body["individualUsage"])["plan"].(map[string]any)
	if !ok || len(plan) == 0 {
		return nil
	}
	end, ok := hud.ParseISO(hud.Str(body["billingCycleEnd"]), time.UTC)
	if !ok {
		return nil
	}
	return map[string]any{
		"retrieved_at":         now,
		"remaining_cents":      plan["remaining"],
		"limit_cents":          plan["limit"],
		"included_spend_cents": plan["used"],
		"billing_cycle_end":    int64(end) * 1000,
		"membership":           body["membershipType"],
		"auto_percent_used":    plan["autoPercentUsed"],
		"api_percent_used":     plan["apiPercentUsed"],
		"cursor_used_pct":      poolUsed(body["autoModelSelectedDisplayMessage"], plan["autoPercentUsed"]),
		"other_used_pct":       poolUsed(body["namedModelSelectedDisplayMessage"], plan["apiPercentUsed"]),
	}
}

func refreshQuota(p paths) {
	if _, err := os.Stat(p.auth); err != nil {
		return
	}
	if !tryLock(p.quotaLock) {
		return
	}
	cookie := sessionCookie(p.auth)
	if cookie == "" {
		return
	}
	raw, ok := dashboardCall(http.MethodGet, quotaURL, cookie, nil)
	if !ok {
		return
	}
	if q := quotaFromSummary(raw, nowSec()); q != nil {
		writePrivate(p.quotaCache, q)
	}
}

func eventCents(ev map[string]any) float64 {
	v := hud.Or(ev["chargedCents"], hud.Obj(ev["tokenUsage"])["totalCents"], 0.0)
	switch x := v.(type) {
	case float64:
		return x
	case string:
		f, _ := strconv.ParseFloat(x, 64)
		return f
	}
	return 0
}

// birthTime is a file's creation time in epoch seconds, or 0.
func birthTime(path string) int64 {
	var st unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BTIME, &st) != nil || st.Mask&unix.STATX_BTIME == 0 {
		return 0
	}
	return st.Btime.Sec
}

// refreshSessionCost sums this session's charged cents from the usage events
// since the transcript was created, cached per session (newest 30 kept).
func refreshSessionCost(p paths, sid, transcript string) {
	if sid == "" {
		return
	}
	if _, err := os.Stat(p.auth); err != nil {
		return
	}
	if !tryLock(p.costLock) {
		return
	}
	cookie := sessionCookie(p.auth)
	if cookie == "" {
		return
	}
	now := nowSec()
	// The transcript's birth time is the session's start; without one, a week.
	start := int64(0)
	if transcript != "" {
		start = birthTime(transcript)
	}
	if start <= 0 {
		start = now - 7*86400
	}
	start -= 300

	cents := 0.0
	events := 0
	for page := 1; page <= eventsMaxPages; page++ {
		body := fmt.Sprintf(`{"teamId":0,"startDate":"%d","endDate":"%d","page":%d,"pageSize":%d}`,
			start*1000, now*1000, page, eventsPageSize)
		raw, ok := dashboardCall(http.MethodPost, eventsURL, cookie, []byte(body))
		if !ok {
			return
		}
		doc := hud.ParseObject(raw)
		list, ok := doc["usageEventsDisplay"].([]any)
		if !ok {
			return
		}
		for _, item := range list {
			if ev, ok := item.(map[string]any); ok && ev["conversationId"] == sid {
				cents += eventCents(ev)
				events++
			}
		}
		if len(list) < eventsPageSize || int64(page*eventsPageSize) >= hud.I(doc["totalUsageEventsCount"]) {
			break
		}
	}

	cache := hud.Obj(hud.ReadJSON(p.costCache))
	cache[sid] = map[string]any{"cents": math.Round(cents*1e6) / 1e6, "events": events, "checked_at": now}
	checked := func(k string) float64 { return hud.F(hud.Obj(cache[k])["checked_at"]) }
	if len(cache) > 30 {
		keys := make([]string, 0, len(cache))
		for k := range cache {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return checked(keys[i]) > checked(keys[j]) })
		for _, k := range keys[30:] {
			delete(cache, k)
		}
	}
	writePrivate(p.costCache, cache)
}

// spawnRefresh detaches a re-run of this binary to do one refresh. A refresh
// must outlive the render and must never hold up the status row.
func spawnRefresh(args ...string) {
	self, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(self, append([]string{"-cursor"}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

func maybeRefreshQuota(p paths) {
	age := int64(999999)
	q, ok := hud.ReadJSON(p.quotaCache).(map[string]any)
	if ok && q["cursor_used_pct"] != nil && q["other_used_pct"] != nil {
		age = nowSec() - hud.I(q["retrieved_at"])
	}
	if age >= p.quotaMaxAge {
		spawnRefresh("--refresh-quota")
	}
}

func maybeRefreshSessionCost(p paths, sid, transcript string) {
	if sid == "" {
		return
	}
	entry := hud.Obj(hud.Obj(hud.ReadJSON(p.costCache))[sid])
	if nowSec()-hud.I(entry["checked_at"]) >= p.costMaxAge {
		spawnRefresh("--refresh-session-cost", "--sid", sid, "--transcript", transcript)
	}
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

func usageColor(pct int) string {
	switch {
	case pct >= 80:
		return green
	case pct >= 20:
		return yellow
	}
	return red
}

func fmtReset(endMS int64) string {
	secs := endMS/1000 - nowSec()
	if secs <= 0 {
		return "soon"
	}
	d, h, m := secs/86400, secs%86400/3600, secs%3600/60
	switch {
	case d > 0:
		if h > 0 {
			return fmt.Sprintf("%dd%dh", d, h)
		}
		return fmt.Sprintf("%dd", d)
	case h > 0:
		if m > 0 {
			return fmt.Sprintf("%dh%dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dm", m)
}

// costFragment is "  cost $0.028" from the cache; nothing until a refresh finds
// a charge.
func costFragment(p paths, sid string) string {
	if sid == "" {
		return ""
	}
	cents := hud.F(hud.Obj(hud.Obj(hud.ReadJSON(p.costCache))[sid])["cents"])
	if cents <= 0 {
		return ""
	}
	u := cents / 100
	var s string
	switch {
	case u < 0.01:
		s = fmt.Sprintf("$%.4f", u)
	case u < 1:
		s = fmt.Sprintf("$%.3f", u)
	case u < 100:
		s = fmt.Sprintf("$%.2f", u)
	default:
		s = fmt.Sprintf("$%.0f", u)
	}
	return "  " + dim + "cost" + reset + " " + magenta + s + reset
}

func poolFragment(label string, used int, emphasize bool) string {
	rem := max(0, min(100, 100-used))
	fmtLabel := dim + label + reset
	if emphasize {
		fmtLabel = bold + label + reset
	}
	return fmt.Sprintf("%s %s%d%%%s", fmtLabel, usageColor(rem), rem, reset)
}

func isCursorModel(id string) bool {
	id = strings.ToLower(id)
	if id == "default" {
		return true
	}
	for _, s := range []string{"grok", "composer", "cursor", "vega"} {
		if strings.Contains(id, s) {
			return true
		}
	}
	return false
}

func normFast(v any) string {
	switch v {
	case true, "true", "enabled", "Enabled", "on":
		return "on"
	case false, "false", "disabled", "Disabled", "off":
		return "off"
	}
	return ""
}

func fastParam(params []any) any {
	for _, item := range params {
		if p, ok := item.(map[string]any); ok && p["id"] == "fast" {
			return p["value"]
		}
	}
	return nil
}

// fastFrom finds the fast-mode switch in a payload or the CLI config. A bare
// false on model.fast is deliberately not an answer: only a parameter says "off".
func fastFrom(doc map[string]any, id string) string {
	model := hud.Obj(doc["model"])
	if fast := hud.Or(model["fast"], model["fast_mode"]); hud.Truthy(fast) {
		if s := normFast(fast); s != "" {
			return s
		}
	}
	if s := normFast(fastParam(hud.List(model["parameters"]))); s != "" {
		return s
	}
	var params []any
	selected := hud.Obj(doc["selectedModel"])
	if id == "" || hud.Str(selected["modelId"]) == id {
		params = append(params, hud.List(selected["parameters"])...)
	}
	params = append(params, hud.List(hud.Obj(doc["modelParameters"])[id])...)
	return normFast(fastParam(params))
}

func wholeNumber(v any) (int, bool) {
	f, ok := hud.Num(v)
	if !ok || f < 0 || f != math.Trunc(f) {
		return 0, false
	}
	return int(f), true
}

func quotaFragment(p paths, modelID string) string {
	q, ok := hud.ReadJSON(p.quotaCache).(map[string]any)
	if !ok {
		return ""
	}
	cursorUsed, ok1 := wholeNumber(q["cursor_used_pct"])
	otherUsed, ok2 := wholeNumber(q["other_used_pct"])
	if !ok1 || !ok2 {
		return ""
	}
	empCursor, empOther := false, false
	if modelID != "" {
		empCursor = isCursorModel(modelID)
		empOther = !empCursor
	}
	out := "  " + poolFragment("cursor", cursorUsed, empCursor) + "  " + poolFragment("other", otherUsed, empOther)
	if end, ok := hud.Num(q["billing_cycle_end"]); ok {
		out += "  " + dim + fmtReset(int64(end)) + reset
	}
	return out
}

func vcsLabel(cwd string) string {
	if _, ok := hud.Output(vcsTimeout, nil, "git", "-C", cwd, "rev-parse", "--git-dir"); ok {
		branch, _ := hud.Output(vcsTimeout, nil, "git", "-C", cwd, "branch", "--show-current")
		if branch = strings.TrimSpace(branch); branch != "" {
			return "git " + branch
		}
		return ""
	}
	if rel, ok := hud.Output(vcsTimeout, nil, "svn", "info", "--show-item", "relative-url", cwd); ok {
		if rel = strings.TrimPrefix(strings.TrimSpace(rel), "^/"); rel != "" {
			return "svn " + rel
		}
	}
	return ""
}

func render(p paths, d map[string]any) string {
	model := hud.Obj(d["model"])
	name := hud.Str(hud.Or(model["display_name"], "unknown"))
	param := hud.Str(model["param_summary"])
	modelID := hud.Str(model["id"])
	sessionID := hud.Str(d["session_id"])
	transcript := hud.Str(d["transcript_path"])
	ws := hud.Obj(d["workspace"])
	cwd := hud.Str(hud.Or(ws["current_dir"], d["cwd"], ""))
	pct := max(0, min(100, int(math.Floor(hud.F(hud.Obj(d["context_window"])["used_percentage"])))))

	maybeRefreshSessionCost(p, sessionID, transcript)

	fast := fastFrom(d, modelID)
	if fast == "" {
		if cfg, ok := hud.ReadJSON(p.cliConfig).(map[string]any); ok {
			fast = fastFrom(cfg, modelID)
		}
	}

	pctColor := green
	if pct >= 80 {
		pctColor = red
	} else if pct >= 50 {
		pctColor = yellow
	}
	const width = 12
	filled := pct * width / 100
	bar := pctColor + hud.Repeat("█", filled)
	if empty := width - filled; empty > 0 {
		bar += reset + dim + hud.Repeat("░", empty)
	}
	bar += reset

	parts := []string{cyan + bold + name + reset}
	// Skip param_summary when the display name already includes it (e.g. "Extra High").
	bare := strings.TrimRight(strings.TrimLeft(strings.ToLower(param), " \t\r\n\v\f("), " \t\r\n\v\f)")
	if fast == "" && strings.Contains(bare, "fast") {
		fast = "on"
	}
	if bare != "" && bare != "fast" && !strings.Contains(strings.ToLower(name), bare) {
		parts = append(parts, dim+param+reset)
	}
	if model["max_mode"] == true {
		parts = append(parts, yellow+"max"+reset)
	}
	switch fast {
	case "on":
		parts = append(parts, yellow+"fast on"+reset)
	case "off":
		parts = append(parts, dim+"fast off"+reset)
	}
	if d["autorun"] == true {
		parts = append(parts, green+"autorun"+reset)
	}
	if vim := hud.Str(hud.Obj(d["vim"])["mode"]); vim != "" {
		parts = append(parts, blue+vim+reset)
	}
	if wt := hud.Str(hud.Obj(d["worktree"])["name"]); wt != "" {
		parts = append(parts, dim+"wt:"+wt+reset)
	}

	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	dirname := cwd[strings.LastIndexByte(cwd, '/')+1:]
	if dirname == "" {
		dirname = cwd
	}
	parts = append(parts, dim+dirname+reset)
	if vcs := vcsLabel(cwd); vcs != "" {
		parts = append(parts, magenta+vcs+reset)
	}

	line2 := fmt.Sprintf("%sctx%s %s %s%d%%%s", dim, reset, bar, pctColor, pct, reset)
	return strings.Join(parts, "  ") + "\n" + line2 + costFragment(p, sessionID) + quotaFragment(p, modelID) + "\n"
}

// Main is `agent-statusline -cursor`.
func Main(args []string) int {
	fs := flag.NewFlagSet("agent-statusline -cursor", flag.ContinueOnError)
	doQuota := fs.Bool("refresh-quota", false, "Internal: fetch the quota cache and exit")
	doCost := fs.Bool("refresh-session-cost", false, "Internal: fetch one session's cost and exit")
	sid := fs.String("sid", "", "Internal: session id for --refresh-session-cost")
	transcript := fs.String("transcript", "", "Internal: transcript for --refresh-session-cost")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	p := resolvePaths()
	switch {
	case *doQuota:
		refreshQuota(p)
		return 0
	case *doCost:
		refreshSessionCost(p, *sid, *transcript)
		return 0
	}

	raw, _ := io.ReadAll(os.Stdin)
	var doc any
	if json.Unmarshal(raw, &doc) != nil || doc == nil || doc == false {
		fmt.Printf("%sunknown%s\nctx %s0%%%s\n", cyan+bold, reset, dim, reset)
		return 0
	}
	maybeRefreshQuota(p)
	fmt.Print(render(p, hud.Obj(doc)))
	return 0
}
