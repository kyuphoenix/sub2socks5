package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	mu                    sync.RWMutex
	subscriptionRefreshMu sync.Mutex
	cfg                   map[string]any
	subState              map[string]any
	runtimeInfo           map[string]any
	proc                  *exec.Cmd
	procDone              chan struct{}
	manualStopRequested   bool
	autoRestartAttempts   int
	runtimeStartedAt      time.Time
	plannedKernel         map[string]any
	releaseList           []any
	downloadState         map[string]any
	rootDir               string
	dataDir               string
	runtimeDir            string
	binDir                string
	publicDir             string
	staticFS              fs.FS
	embeddedVersion       string
	autoUpdateLastRun     map[string]time.Time
	autoUpdateLastAttempt map[string]time.Time
	nodeDelayResults      map[string]any
}

const defaultAppVersion = "0.1.0"

func Run() error {
	return RunWithStaticFSAndVersion(nil, "")
}

func RunWithStaticFS(staticFS fs.FS) error {
	return RunWithStaticFSAndVersion(staticFS, "")
}

func RunWithStaticFSAndVersion(staticFS fs.FS, embeddedVersion string) error {
	cwd, err := os.Getwd()
	must(err)
	app := &App{
		rootDir:         cwd,
		dataDir:         filepath.Join(cwd, "internal", "data"),
		runtimeDir:      filepath.Join(cwd, "internal", "runtime"),
		binDir:          filepath.Join(cwd, "internal", "bin"),
		publicDir:       filepath.Join(cwd, "internal", "public"),
		staticFS:        staticFS,
		embeddedVersion: strings.TrimSpace(embeddedVersion),
		runtimeInfo: map[string]any{
			"state":   "stopped",
			"running": false,
			"logs":    []string{},
		},
		plannedKernel:         nil,
		releaseList:           []any{},
		downloadState:         map[string]any{"active": false, "steps": []any{}, "progress": nil, "updatedAt": nil},
		autoUpdateLastRun:     map[string]time.Time{},
		autoUpdateLastAttempt: map[string]time.Time{},
		nodeDelayResults:      map[string]any{},
	}
	must(os.MkdirAll(app.dataDir, 0o755))
	must(os.MkdirAll(app.runtimeDir, 0o755))
	must(os.MkdirAll(app.binDir, 0o755))
	must(app.loadOrInit())

	if getBool(getMap(app.cfg, "app"), "autoStart", false) {
		app.mu.Lock()
		if err := app.startRuntimeLocked(); err != nil {
			app.appendRuntimeLog("auto start failed: " + err.Error())
		}
		app.mu.Unlock()
	}

	go app.runSubscriptionAutoUpdateScheduler()

	host := getString(getMap(app.cfg, "app"), "host", "0.0.0.0")
	port := getInt(getMap(app.cfg, "app"), "port", 18080)
	addr := fmt.Sprintf("%s:%d", host, port)
	ver := app.resolveAppVersion()
	fmt.Printf("sub2socks5 %s Web UI listening on http://%s\n", formatDisplayVersion(ver), addr)
	return newHTTPServer(addr, newHTTPHandler(app)).ListenAndServe()
}

const (
	subscriptionRefreshTimeout               = 90 * time.Second
	autoUpdateFailureRetryDelay              = 5 * time.Minute
	maxAPIRequestBodyBytes                   = 2 << 20
	maxKernelArchiveBytes                    = 512 << 20
	kernelDownloadTimeout                    = 30 * time.Minute
	kernelDownloadIdleTimeout                = 2 * time.Minute
	kernelDownloadProgressInterval           = 250 * time.Millisecond
	kernelDownloadProgressBytes        int64 = 1 << 20
	maxRuntimeLogLineBytes                   = 16 << 10
	runtimeLogTruncatedSuffix                = " [truncated]"
	autoRestartStablePeriod                  = 5 * time.Minute
	maxAutoRestartDelay                      = 30 * time.Second
	proxyDelayControllerStartupTimeout       = 6 * time.Second
	proxyDelayControllerRetryInterval        = 150 * time.Millisecond
	runtimeDelaySnapshotTimeout              = 3 * time.Second
	maxClashProxyResponseBytes         int64 = 8 << 20
)

const clashAPIBaseURL = "http://127.0.0.1:19090"

func newHTTPHandler(app *App) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/version", app.handleVersion)
	mux.HandleFunc("/api/app/update/check", app.handleAppUpdateCheck)
	mux.HandleFunc("/api/app/update/apply", app.handleAppUpdateApply)
	mux.HandleFunc("/api/config", app.handleConfig)
	mux.HandleFunc("/api/subscription/refresh", app.handleSubscriptionRefresh)
	mux.HandleFunc("/api/nodes", app.handleNodes)
	mux.HandleFunc("/api/nodes/import", app.handleNodeImport)
	mux.HandleFunc("/api/nodes/check", app.handleNodesCheck)
	mux.HandleFunc("/api/nodes/delays", app.handleNodeDelays)
	mux.HandleFunc("/api/nodes/egress", app.handleNodesEgress)
	mux.HandleFunc("/api/ports/next", app.handleNextPort)
	mux.HandleFunc("/api/socks5/test", app.handleSocks5Test)
	mux.HandleFunc("/api/proxy/test", app.handleSocks5Test)
	mux.HandleFunc("/api/runtime/generate", app.handleRuntimeGenerate)
	mux.HandleFunc("/api/runtime/start", app.handleRuntimeStart)
	mux.HandleFunc("/api/runtime/stop", app.handleRuntimeStop)
	mux.HandleFunc("/api/runtime/logs", app.handleRuntimeLogs)
	mux.HandleFunc("/api/runtime/generated", app.handleRuntimeGenerated)
	mux.HandleFunc("/api/kernel/architecture", app.handleKernelArch)
	mux.HandleFunc("/api/kernel/status", app.handleKernelStatus)
	mux.HandleFunc("/api/kernel/releases", app.handleKernelReleases)
	mux.HandleFunc("/api/kernel/releases/update", app.handleKernelReleasesUpdate)
	mux.HandleFunc("/api/kernel/plan", app.handleKernelPlan)
	mux.HandleFunc("/api/kernel/download", app.handleKernelDownload)
	mux.HandleFunc("/", app.handleStatic)
	return withCORS(withRequestBodyLimit(mux, maxAPIRequestBodyBytes))
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      35 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

func withRequestBodyLimit(next http.Handler, maxBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) runSubscriptionAutoUpdateScheduler() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for now := range ticker.C {
		a.runSubscriptionAutoUpdate(now)
	}
}

func (a *App) runSubscriptionAutoUpdate(now time.Time) {
	if !a.subscriptionRefreshMu.TryLock() {
		return
	}
	defer a.subscriptionRefreshMu.Unlock()

	a.mu.RLock()
	subCfg := cloneMap(getMap(a.cfg, "subscription"))
	lastRun := cloneTimeMap(a.autoUpdateLastRun)
	lastAttempt := cloneTimeMap(a.autoUpdateLastAttempt)
	a.mu.RUnlock()

	auto := getMap(subCfg, "autoUpdate")
	scope := strings.TrimSpace(mustStr(auto["scope"]))
	if scope == "" || scope == "off" {
		return
	}

	if scope == "simultaneous" {
		key := "simultaneous"
		if !shouldAttemptAutoUpdate(now, lastRun[key], lastAttempt[key], auto) {
			return
		}
		a.recordAutoUpdateAttempt(key, now)
		ctx, cancel := context.WithTimeout(context.Background(), subscriptionRefreshTimeout)
		result := fetchSubscriptionWithContext(ctx, subCfg)
		cancel()
		if result.succeeded == 0 {
			a.mu.Lock()
			a.appendRuntimeLog("auto update failed: " + subscriptionFetchFailure(result).Error())
			a.mu.Unlock()
			return
		}
		state := result.state
		state["updatedAt"] = now.Format(time.RFC3339)
		a.mu.Lock()
		defer a.mu.Unlock()
		if !reflect.DeepEqual(getMap(a.cfg, "subscription"), subCfg) {
			a.appendRuntimeLog("auto update skipped because subscription settings changed during refresh")
			return
		}
		if err := writeJSON(filepath.Join(a.dataDir, "subscription-state.json"), state); err != nil {
			a.appendRuntimeLog("auto update failed: " + err.Error())
			return
		}
		a.subState = state
		a.autoUpdateLastRun[key] = now
		a.appendRuntimeLog("auto update completed (simultaneous)")
		a.applyGroupKeywordRulesLocked()
		return
	}

	if scope != "independent" {
		return
	}
	urls := normalizeSubscriptionURLs(subCfg)
	items := getSlice(auto, "items")
	if len(urls) == 0 || len(items) == 0 {
		return
	}
	for idx := 0; idx < len(urls) && idx < len(items); idx++ {
		item, ok := items[idx].(map[string]any)
		if !ok {
			continue
		}
		key := fmt.Sprintf("independent:%d", idx)
		if !shouldAttemptAutoUpdate(now, lastRun[key], lastAttempt[key], item) {
			continue
		}
		a.recordAutoUpdateAttempt(key, now)
		localSub := cloneMap(subCfg)
		localSub["url"] = urls[idx]
		localSub["urls"] = []any{urls[idx]}
		ctx, cancel := context.WithTimeout(context.Background(), subscriptionRefreshTimeout)
		result := fetchSubscriptionWithContext(ctx, localSub)
		cancel()
		if result.succeeded == 0 {
			a.mu.Lock()
			a.appendRuntimeLog(fmt.Sprintf("auto update failed (independent #%d): %v", idx+1, subscriptionFetchFailure(result)))
			a.mu.Unlock()
			continue
		}
		state := result.state
		state["updatedAt"] = now.Format(time.RFC3339)
		a.mu.Lock()
		if !reflect.DeepEqual(getMap(a.cfg, "subscription"), subCfg) {
			a.appendRuntimeLog("auto update skipped because subscription settings changed during refresh")
			a.mu.Unlock()
			return
		}
		merged := mergeSubscriptionState(a.subState, state)
		if err := writeJSON(filepath.Join(a.dataDir, "subscription-state.json"), merged); err != nil {
			a.appendRuntimeLog(fmt.Sprintf("auto update failed (independent #%d): %v", idx+1, err))
			a.mu.Unlock()
			continue
		}
		a.subState = merged
		a.autoUpdateLastRun[key] = now
		a.appendRuntimeLog(fmt.Sprintf("auto update completed (independent #%d)", idx+1))
		a.applyGroupKeywordRulesLocked()
		a.mu.Unlock()
	}
}

func shouldAttemptAutoUpdate(now, lastRun, lastAttempt time.Time, cfg map[string]any) bool {
	if !shouldRunAutoUpdate(now, lastRun, cfg) {
		return false
	}
	return lastAttempt.IsZero() || now.Sub(lastAttempt) >= autoUpdateFailureRetryDelay
}

func cloneTimeMap(in map[string]time.Time) map[string]time.Time {
	out := make(map[string]time.Time, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (a *App) recordAutoUpdateAttempt(key string, now time.Time) {
	a.mu.Lock()
	if a.autoUpdateLastAttempt == nil {
		a.autoUpdateLastAttempt = map[string]time.Time{}
	}
	a.autoUpdateLastAttempt[key] = now
	a.mu.Unlock()
}

func shouldRunAutoUpdate(now, last time.Time, cfg map[string]any) bool {
	mode := strings.TrimSpace(mustStr(cfg["mode"]))
	if mode == "" {
		mode = "interval"
	}
	if mode == "interval" {
		minutes := int(toFloat(cfg["intervalMinutes"]))
		if minutes <= 0 {
			minutes = 60
		}
		if last.IsZero() {
			return true
		}
		return now.Sub(last) >= time.Duration(minutes)*time.Minute
	}

	if mode == "schedule" {
		timeText := strings.TrimSpace(mustStr(cfg["time"]))
		if timeText == "" {
			timeText = "03:00"
		}
		parts := strings.Split(timeText, ":")
		if len(parts) != 2 {
			return false
		}
		hh, err1 := strconv.Atoi(parts[0])
		mm, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
			return false
		}
		target := time.Date(now.Year(), now.Month(), now.Day(), hh, mm, 0, 0, now.Location())
		if now.Before(target) {
			return false
		}

		dayMode := strings.TrimSpace(mustStr(cfg["dayMode"]))
		if dayMode == "" {
			dayMode = "daily"
		}
		if last.IsZero() {
			return true
		}
		lastDay := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, last.Location())
		nowDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		days := int(nowDay.Sub(lastDay).Hours() / 24)
		switch dayMode {
		case "daily":
			return days >= 1
		case "every3days":
			return days >= 3
		case "weekly":
			return days >= 7
		default:
			return days >= 1
		}
	}

	return false
}

func normalizeSubscriptionURLs(sub map[string]any) []string {
	urls := []string{}
	for _, v := range getSlice(sub, "urls") {
		s := strings.TrimSpace(mustStr(v))
		if s != "" {
			urls = append(urls, s)
		}
	}
	if len(urls) == 0 {
		if s := strings.TrimSpace(getString(sub, "url", "")); s != "" {
			urls = append(urls, s)
		}
	}
	return urls
}

func mergeSubscriptionState(base, incoming map[string]any) map[string]any {
	out := map[string]any{"raw": "", "nodes": []any{}, "warnings": []any{}, "updatedAt": nil}
	if base != nil {
		out = cloneMap(base)
	}
	nodes := map[string]map[string]any{}
	appendNodes := func(items []any) {
		for _, n := range items {
			m, ok := n.(map[string]any)
			if !ok {
				continue
			}
			tag := strings.TrimSpace(mustStr(m["tag"]))
			if tag == "" {
				continue
			}
			nodes[tag] = m
		}
	}
	appendNodes(getSlice(out, "nodes"))
	appendNodes(getSlice(incoming, "nodes"))
	mergedNodes := make([]any, 0, len(nodes))
	for _, n := range nodes {
		mergedNodes = append(mergedNodes, n)
	}
	sort.SliceStable(mergedNodes, func(i, j int) bool {
		mi, _ := mergedNodes[i].(map[string]any)
		mj, _ := mergedNodes[j].(map[string]any)
		return mustStr(mi["tag"]) < mustStr(mj["tag"])
	})
	out["nodes"] = mergedNodes

	warns := []any{}
	warns = append(warns, getSlice(out, "warnings")...)
	warns = append(warns, getSlice(incoming, "warnings")...)
	out["warnings"] = warns
	out["updatedAt"] = incoming["updatedAt"]
	out["raw"] = incoming["raw"]
	return out
}

func (a *App) refreshSubscription(ctx context.Context, reason string) (map[string]any, error) {
	a.subscriptionRefreshMu.Lock()
	defer a.subscriptionRefreshMu.Unlock()

	a.mu.RLock()
	subCfg := cloneMap(getMap(a.cfg, "subscription"))
	a.mu.RUnlock()

	ctx, cancel := context.WithTimeout(ctx, subscriptionRefreshTimeout)
	defer cancel()
	result := fetchSubscriptionWithContext(ctx, subCfg)
	if result.succeeded == 0 {
		err := subscriptionFetchFailure(result)
		a.mu.Lock()
		a.appendRuntimeLog("subscription refresh failed (" + reason + "): " + err.Error())
		a.mu.Unlock()
		return nil, err
	}

	state := result.state
	state["updatedAt"] = time.Now().Format(time.RFC3339)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !reflect.DeepEqual(getMap(a.cfg, "subscription"), subCfg) {
		return nil, fmt.Errorf("subscription settings changed during refresh; please retry")
	}
	if err := writeJSON(filepath.Join(a.dataDir, "subscription-state.json"), state); err != nil {
		return nil, err
	}
	a.subState = state
	a.appendRuntimeLog("subscription refreshed: " + reason)
	a.applyGroupKeywordRulesLocked()
	return cloneMap(state), nil
}

func (a *App) applyGroupKeywordRulesLocked() {
	if err := a.applyGroupKeywordRules(); err != nil {
		a.appendRuntimeLog("apply group keyword rules: " + err.Error())
	}
}

// applyGroupKeywordRules must be called with a.mu held. It recomputes each
// node group's members from its comma-separated keyword rule against the
// currently available base nodes and persists the config only when the matched
// node set actually changed.
func (a *App) applyGroupKeywordRules() error {
	cfg := a.cfg
	nr := getMap(cfg, "nodeRegistry")
	groups := getSlice(nr, "groups")
	if len(groups) == 0 {
		return nil
	}

	baseTags := []string{}
	seen := map[string]bool{}
	addBase := func(m map[string]any) {
		if t := strings.TrimSpace(mustStr(m["tag"])); t != "" && !seen[t] {
			seen[t] = true
			baseTags = append(baseTags, t)
		}
	}
	for _, n := range getSlice(a.subState, "nodes") {
		if m, ok := n.(map[string]any); ok {
			addBase(m)
		}
	}
	for _, n := range getSlice(nr, "manualNodes") {
		if m, ok := n.(map[string]any); ok {
			addBase(m)
		}
	}

	changed := false
	for _, raw := range groups {
		g, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		keywords := splitKeywords(mustStr(g["keywords"]))
		if len(keywords) == 0 {
			continue
		}
		matched := []string{}
		for _, t := range baseTags {
			if keywordMatchesAny(t, keywords) {
				matched = append(matched, t)
			}
		}
		if sameTagSetToStrings(currentGroupMembers(g), matched) {
			continue
		}
		members := make([]any, 0, len(matched))
		for _, s := range matched {
			members = append(members, s)
		}
		g["members"] = members
		changed = true
	}
	if !changed {
		return nil
	}
	if err := writeJSON(filepath.Join(a.dataDir, "app-config.json"), cfg); err != nil {
		return err
	}
	a.appendRuntimeLog("applied group keyword rules after subscription refresh")
	return nil
}

func subscriptionFetchFailure(result subscriptionFetchResult) error {
	detail := "no subscription source succeeded"
	warnings := getSlice(result.state, "warnings")
	if len(warnings) > 0 {
		detail = mustStr(warnings[0])
	}
	if result.attempted == 0 {
		return fmt.Errorf("no subscription URL configured: %s", detail)
	}
	return fmt.Errorf("all %d subscription source(s) failed: %s", result.attempted, detail)
}

func (a *App) loadOrInit() error {
	cfgPath := filepath.Join(a.dataDir, "app-config.json")
	subPath := filepath.Join(a.dataDir, "subscription-state.json")
	archPath := filepath.Join(a.dataDir, "architecture-info.json")
	plannedPath := filepath.Join(a.dataDir, "planned-kernel-info.json")
	releasePath := filepath.Join(a.dataDir, "release-list.json")
	generatedPath := filepath.Join(a.runtimeDir, "sing-box.json")

	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		a.cfg = defaultConfig()
		if err := writeJSON(cfgPath, a.cfg); err != nil {
			return err
		}
	} else {
		var cfg map[string]any
		if err := readJSON(cfgPath, &cfg); err != nil {
			return err
		}
		a.cfg = mergeMap(defaultConfig(), cfg)
	}
	var cfgChanged bool
	a.cfg, cfgChanged = normalizeAppConfig(a.cfg)
	if cfgChanged {
		if err := writeJSON(cfgPath, a.cfg); err != nil {
			return err
		}
	}

	if _, err := os.Stat(subPath); errors.Is(err, os.ErrNotExist) {
		a.subState = map[string]any{"raw": "", "nodes": []any{}, "warnings": []any{}, "updatedAt": nil}
		if err := writeJSON(subPath, a.subState); err != nil {
			return err
		}
	} else {
		var st map[string]any
		if err := readJSON(subPath, &st); err != nil {
			return err
		}
		a.subState = st
	}

	if _, err := os.Stat(archPath); errors.Is(err, os.ErrNotExist) {
		if err := writeJSON(archPath, detectPlatform()); err != nil {
			return err
		}
	}

	if _, err := os.Stat(plannedPath); errors.Is(err, os.ErrNotExist) {
		if err := writeJSON(plannedPath, nil); err != nil {
			return err
		}
	} else {
		var planned map[string]any
		if err := readJSON(plannedPath, &planned); err == nil {
			a.plannedKernel = planned
		}
	}

	if _, err := os.Stat(releasePath); errors.Is(err, os.ErrNotExist) {
		if err := writeJSON(releasePath, []any{}); err != nil {
			return err
		}
	} else {
		var releases []any
		if err := readJSON(releasePath, &releases); err == nil {
			a.releaseList = releases
		}
	}

	if _, err := os.Stat(generatedPath); errors.Is(err, os.ErrNotExist) || cfgChanged {
		generated := buildSingBoxConfig(a.cfg, a.subState)
		if err := writeJSON(generatedPath, generated); err != nil {
			return err
		}
	}

	return nil
}

func (a *App) resolveAppVersion() string {
	if a != nil {
		a.mu.RLock()
		rootDir := a.rootDir
		embedded := a.embeddedVersion
		a.mu.RUnlock()

		if rootDir != "" {
			versionFile := filepath.Join(rootDir, "version")
			if content, err := os.ReadFile(versionFile); err == nil {
				if v := strings.TrimSpace(string(content)); v != "" {
					return v
				}
			}
		}
		if v := strings.TrimSpace(embedded); v != "" {
			return v
		}
	}
	return defaultAppVersion
}

func formatDisplayVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "v" + defaultAppVersion
	}
	if strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V") {
		return v
	}
	return "v" + v
}

func (a *App) AppVersion() string {
	return a.resolveAppVersion()
}

func (a *App) DisplayVersion() string {
	return formatDisplayVersion(a.resolveAppVersion())
}

func (a *App) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, "GET, HEAD")
		return
	}
	ver := a.resolveAppVersion()
	ok(w, map[string]any{
		"version":        ver,
		"displayVersion": formatDisplayVersion(ver),
	})
}

func parseVersionParts(v string) []int {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if n, err := strconv.Atoi(p); err == nil {
			nums = append(nums, n)
		} else {
			nums = append(nums, 0)
		}
	}
	return nums
}

func compareSemver(v1, v2 string) int {
	p1 := parseVersionParts(v1)
	p2 := parseVersionParts(v2)
	maxLen := len(p1)
	if len(p2) > maxLen {
		maxLen = len(p2)
	}
	for i := 0; i < maxLen; i++ {
		var n1, n2 int
		if i < len(p1) {
			n1 = p1[i]
		}
		if i < len(p2) {
			n2 = p2[i]
		}
		if n1 < n2 {
			return -1
		}
		if n1 > n2 {
			return 1
		}
	}
	return 0
}

func pickAppAsset(assets []any, osName, archName string) map[string]any {
	targetArch := archName
	if targetArch == "amd64" {
		targetArch = "x64"
	}
	expectedPattern := fmt.Sprintf("%s-%s", osName, targetArch)
	for _, it := range assets {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name := strings.ToLower(mustStr(m["name"]))
		if strings.Contains(name, expectedPattern) && strings.HasSuffix(name, ".zip") {
			return m
		}
	}
	for _, it := range assets {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		name := strings.ToLower(mustStr(m["name"]))
		if strings.Contains(name, osName) && strings.Contains(name, targetArch) {
			return m
		}
	}
	return nil
}

func (a *App) handleAppUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w, "GET, POST")
		return
	}
	currentVer := a.resolveAppVersion()
	currentDisplay := formatDisplayVersion(currentVer)

	req, err := newGitHubRequest(http.MethodGet, "https://api.github.com/repos/kyuphoenix/sub2socks5/releases/latest")
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	req = req.WithContext(r.Context())
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, "检查更新失败: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		fail(w, http.StatusBadGateway, fmt.Sprintf("GitHub 接口返回异常: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body))))
		return
	}

	var rel map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		fail(w, http.StatusInternalServerError, "解析 Release 数据失败: "+err.Error())
		return
	}

	rawTag := mustStr(rel["tag_name"])
	latestVer := strings.TrimPrefix(strings.TrimPrefix(rawTag, "v"), "V")
	latestDisplay := formatDisplayVersion(rawTag)
	hasUpdate := compareSemver(currentVer, latestVer) < 0

	platform := detectPlatform()
	osName := mustStr(platform["os"])
	archName := mustStr(platform["archName"])
	assets := getSlice(rel, "assets")
	matchedAsset := pickAppAsset(assets, osName, archName)

	var assetInfo map[string]any
	if matchedAsset != nil {
		assetInfo = map[string]any{
			"name":        mustStr(matchedAsset["name"]),
			"downloadUrl": mustStr(matchedAsset["browser_download_url"]),
			"size":        int(toFloat(matchedAsset["size"])),
		}
	}

	ok(w, map[string]any{
		"ok":                    true,
		"currentVersion":        currentVer,
		"currentDisplayVersion": currentDisplay,
		"latestVersion":         latestVer,
		"latestDisplayVersion":  latestDisplay,
		"hasUpdate":             hasUpdate,
		"releaseName":           mustStr(rel["name"]),
		"publishedAt":           mustStr(rel["published_at"]),
		"changelog":             mustStr(rel["body"]),
		"htmlUrl":               mustStr(rel["html_url"]),
		"asset":                 assetInfo,
	})
}

func (a *App) handleAppUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	targetVer := strings.TrimSpace(mustStr(body["version"]))
	if targetVer == "" {
		fail(w, http.StatusBadRequest, "缺少目标版本号")
		return
	}
	cleanVer := strings.TrimPrefix(strings.TrimPrefix(targetVer, "v"), "V")
	tagName := "v" + cleanVer
	if strings.HasPrefix(targetVer, "v") || strings.HasPrefix(targetVer, "V") {
		tagName = targetVer
	}

	releaseURL := fmt.Sprintf("https://api.github.com/repos/kyuphoenix/sub2socks5/releases/tags/%s", urlEscapePath(tagName))
	req, err := newGitHubRequest(http.MethodGet, releaseURL)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	req = req.WithContext(r.Context())
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		fail(w, http.StatusBadGateway, "获取目标 Release 信息失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		fail(w, http.StatusBadGateway, fmt.Sprintf("GitHub 接口返回异常: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(respBody))))
		return
	}
	var rel map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		fail(w, http.StatusInternalServerError, "解析 Release 数据失败: "+err.Error())
		return
	}

	platform := detectPlatform()
	osName := mustStr(platform["os"])
	archName := mustStr(platform["archName"])
	matchedAsset := pickAppAsset(getSlice(rel, "assets"), osName, archName)
	if matchedAsset == nil {
		fail(w, http.StatusNotFound, fmt.Sprintf("Release %s 中未找到适配当前系统 (%s-%s) 的程序文件", tagName, osName, archName))
		return
	}
	assetName := mustStr(matchedAsset["name"])
	downloadURL := mustStr(matchedAsset["browser_download_url"])
	expectedSize := int64(toFloat(matchedAsset["size"]))
	if assetName == "" || downloadURL == "" {
		fail(w, http.StatusBadGateway, "Release 安装包信息不完整")
		return
	}

	exePath, err := os.Executable()
	if err != nil {
		fail(w, http.StatusInternalServerError, "定位当前程序路径失败: "+err.Error())
		return
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}

	tmpDir, err := os.MkdirTemp("", "sub2socks5-update-")
	if err != nil {
		fail(w, http.StatusInternalServerError, "创建更新临时目录失败: "+err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	downloadedPath := filepath.Join(tmpDir, filepath.Base(assetName))
	downloadCtx, cancel := context.WithTimeout(r.Context(), kernelDownloadTimeout)
	defer cancel()
	if _, err := downloadKernelArchive(downloadCtx, newKernelDownloadClient(), downloadURL, downloadedPath, expectedSize, maxKernelArchiveBytes, kernelDownloadIdleTimeout, nil); err != nil {
		fail(w, http.StatusBadGateway, "下载更新程序失败: "+err.Error())
		return
	}

	newBinPath := downloadedPath
	if strings.HasSuffix(strings.ToLower(assetName), ".zip") {
		extractDir := filepath.Join(tmpDir, "extract")
		if err := os.MkdirAll(extractDir, 0o755); err != nil {
			fail(w, http.StatusInternalServerError, "创建解压目录失败: "+err.Error())
			return
		}
		if err := extractZip(downloadedPath, extractDir); err != nil {
			fail(w, http.StatusInternalServerError, "解压更新包失败: "+err.Error())
			return
		}
		found, err := findAppBinaryFile(extractDir, osName)
		if err != nil {
			fail(w, http.StatusInternalServerError, "解压包中未找到可执行文件: "+err.Error())
			return
		}
		newBinPath = found
	}

	if err := replaceSelfExecutable(exePath, newBinPath); err != nil {
		fail(w, http.StatusInternalServerError, "替换程序文件失败: "+err.Error())
		return
	}

	a.mu.RLock()
	rootDir := a.rootDir
	a.mu.RUnlock()
	if rootDir != "" {
		versionFile := filepath.Join(rootDir, "version")
		if _, err := os.Stat(versionFile); err == nil {
			_ = os.WriteFile(versionFile, []byte(cleanVer+"\n"), 0o644)
		}
	}

	displayVer := formatDisplayVersion(cleanVer)
	ok(w, map[string]any{
		"ok":              true,
		"version":         cleanVer,
		"displayVersion":  displayVer,
		"assetName":       assetName,
		"restartRequired": true,
		"message":         fmt.Sprintf("已下载并替换程序至 %s，请重启程序以生效", displayVer),
	})
}

func (a *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ver := a.resolveAppVersion()
		displayVer := formatDisplayVersion(ver)
		kernel := a.kernelStatus()
		arch := a.activePlatform()
		a.mu.RLock()
		payload, err := json.Marshal(map[string]any{
			"config":             a.cfg,
			"subscription":       a.subState,
			"availableOutbounds": collectOutbounds(a.cfg, a.subState),
			"runtime":            a.runtimeInfo,
			"kernel":             kernel,
			"architecture":       arch,
			"plannedKernel":      a.plannedKernel,
			"releaseList":        a.releaseList,
			"download":           a.downloadState,
			"appVersion":         ver,
			"displayVersion":     displayVer,
		})
		a.mu.RUnlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
	case http.MethodPost:
		var body map[string]any
		if err := decodeJSON(r.Body, &body); err != nil {
			failDecodeJSON(w, err)
			return
		}
		skipRuntimeRestart := strings.TrimSpace(r.Header.Get("x-skip-runtime-restart")) == "1"
		a.mu.Lock()
		a.cfg, _ = normalizeAppConfig(body)
		if err := writeJSON(filepath.Join(a.dataDir, "app-config.json"), a.cfg); err != nil {
			a.mu.Unlock()
			fail(w, http.StatusInternalServerError, "保存配置失败: "+err.Error())
			return
		}
		generated := buildSingBoxConfig(a.cfg, a.subState)
		if err := writeJSON(filepath.Join(a.runtimeDir, "sing-box.json"), generated); err != nil {
			a.mu.Unlock()
			fail(w, http.StatusInternalServerError, "写入运行配置失败: "+err.Error())
			return
		}
		wasRunning := a.proc != nil && a.proc.Process != nil
		if wasRunning && !skipRuntimeRestart {
			if err := a.startRuntimeLocked(); err != nil {
				a.appendRuntimeLog("apply config failed: " + err.Error())
				a.mu.Unlock()
				fail(w, http.StatusInternalServerError, err.Error())
				return
			}
			a.appendRuntimeLog("config applied and runtime restarted")
		}
		payload, err := json.Marshal(map[string]any{"ok": true, "generated": generated, "runtime": a.runtimeInfo})
		a.mu.Unlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (a *App) handleSubscriptionRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	state, err := a.refreshSubscription(r.Context(), "manual")
	if err != nil {
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	ok(w, state)
}

func (a *App) handleNodes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ver := a.resolveAppVersion()
		displayVer := formatDisplayVersion(ver)
		a.mu.RLock()
		nr := getMap(a.cfg, "nodeRegistry")
		payload, err := json.Marshal(map[string]any{
			"subscriptionNodes":        getSlice(a.subState, "nodes"),
			"disabledSubscriptionTags": getSlice(nr, "disabledSubscriptionTags"),
			"manualNodes":              getSlice(nr, "manualNodes"),
			"groups":                   getSlice(nr, "groups"),
			"chains":                   getSlice(nr, "chains"),
			"availableOutbounds":       collectOutbounds(a.cfg, a.subState),
			"fallbackStates":           map[string]any{},
			"nodeDelays":               nonNilMap(a.nodeDelayResults),
			"appVersion":               ver,
			"displayVersion":           displayVer,
		})
		a.mu.RUnlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
	case http.MethodPost:
		var body map[string]any
		if err := decodeJSON(r.Body, &body); err != nil {
			failDecodeJSON(w, err)
			return
		}
		a.mu.Lock()
		nr := getMap(a.cfg, "nodeRegistry")
		nr["manualNodes"] = getSlice(body, "manualNodes")
		nr["groups"] = getSlice(body, "groups")
		nr["chains"] = getSlice(body, "chains")
		nr["disabledSubscriptionTags"] = getSlice(body, "disabledSubscriptionTags")
		a.cfg["nodeRegistry"] = nr
		a.cfg, _ = normalizeAppConfig(a.cfg)
		if err := writeJSON(filepath.Join(a.dataDir, "app-config.json"), a.cfg); err != nil {
			a.mu.Unlock()
			fail(w, http.StatusInternalServerError, "保存节点配置失败: "+err.Error())
			return
		}
		generated := buildSingBoxConfig(a.cfg, a.subState)
		if err := writeJSON(filepath.Join(a.runtimeDir, "sing-box.json"), generated); err != nil {
			a.mu.Unlock()
			fail(w, http.StatusInternalServerError, "写入运行配置失败: "+err.Error())
			return
		}
		if a.proc != nil && a.proc.Process != nil {
			if err := a.startRuntimeLocked(); err != nil {
				a.appendRuntimeLog("apply node config failed: " + err.Error())
				a.mu.Unlock()
				fail(w, http.StatusInternalServerError, err.Error())
				return
			}
			a.appendRuntimeLog("node config applied and runtime restarted")
		}
		payload, err := json.Marshal(map[string]any{
			"ok":                 true,
			"manualNodes":        nr["manualNodes"],
			"groups":             nr["groups"],
			"chains":             nr["chains"],
			"availableOutbounds": collectOutbounds(a.cfg, a.subState),
		})
		a.mu.Unlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (a *App) handleNodeImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	res := parseManualNodeInput(mustStr(body["raw"]))
	ok(w, res)
}

func (a *App) handleNodesCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	tags := []string{}
	for _, t := range getSlice(body, "tags") {
		s := strings.TrimSpace(mustStr(t))
		if s != "" {
			tags = append(tags, s)
		}
	}
	if len(tags) == 0 {
		fail(w, 400, "Missing node tags for check")
		return
	}
	urlToTest := mustStr(body["url"])
	testURLs := proxyDelayCandidateURLs(urlToTest)
	timeout := int(toFloat(body["timeoutMs"]))
	if timeout <= 0 {
		timeout = 5000
	}
	readyCtx, cancelReady := context.WithTimeout(r.Context(), proxyDelayControllerStartupTimeout)
	readyErr := waitForProxyDelayController(readyCtx, proxyDelayControllerRetryInterval, probeProxyDelayController)
	cancelReady()
	if readyErr != nil {
		checkedAt := time.Now().Format(time.RFC3339)
		results := map[string]any{}
		for _, tag := range tags {
			results[tag] = map[string]any{
				"ok":         false,
				"text":       "失败",
				"error":      readyErr.Error(),
				"checkedAt":  checkedAt,
				"checkedTag": tag,
				"source":     "manual",
			}
		}
		a.mergeNodeDelayResults(results)
		ok(w, map[string]any{"ok": true, "url": testURLs[0], "urls": testURLs, "timeoutMs": timeout, "results": results})
		return
	}
	results := map[string]any{}
	for _, tag := range tags {
		if r.Context().Err() != nil {
			break
		}
		delay, usedURL, err := firstSuccessfulProxyDelay(testURLs, func(testURL string) (int, error) {
			return measureProxyDelayWithContext(r.Context(), tag, testURL, timeout)
		})
		if err != nil {
			results[tag] = map[string]any{"ok": false, "text": "失败", "error": err.Error(), "checkedAt": time.Now().Format(time.RFC3339), "checkedTag": tag, "source": "manual"}
			continue
		}
		results[tag] = map[string]any{"ok": true, "delay": delay, "text": fmt.Sprintf("%d ms", delay), "url": usedURL, "checkedAt": time.Now().Format(time.RFC3339), "checkedTag": tag, "source": "manual"}
	}
	a.mergeNodeDelayResults(results)
	ok(w, map[string]any{"ok": true, "url": testURLs[0], "urls": testURLs, "timeoutMs": timeout, "results": results})
}

func (a *App) handleNodeDelays(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}

	a.mu.RLock()
	running := getBool(a.runtimeInfo, "running", false)
	cached := cloneMap(nonNilMap(a.nodeDelayResults))
	a.mu.RUnlock()
	if !running {
		ok(w, map[string]any{"ok": true, "running": false, "ready": false, "results": cached})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), runtimeDelaySnapshotTimeout)
	liveResults, err := fetchClashProxyDelayResults(ctx)
	cancel()
	if err != nil {
		ok(w, map[string]any{"ok": true, "running": true, "ready": false, "results": cached})
		return
	}

	results := a.mergeNodeDelayResults(liveResults)
	ok(w, map[string]any{"ok": true, "running": true, "ready": true, "results": results})
}

func (a *App) handleNextPort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	host := mustStr(body["host"])
	if host == "" {
		host = "127.0.0.1"
	}
	start := int(toFloat(body["start"]))
	if start <= 0 {
		fail(w, 400, "Invalid start port")
		return
	}
	excluded := map[int]bool{}
	for _, v := range getSlice(body, "exclude") {
		if ep := int(toFloat(v)); ep > 0 {
			excluded[ep] = true
		}
	}
	p := findPortExcluding(host, start, excluded)
	ok(w, map[string]any{"host": host, "port": p})
}

func (a *App) handleSocks5Test(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	host := strings.TrimSpace(mustStr(body["listen"]))
	if host == "" {
		host = "127.0.0.1"
	}
	port := int(toFloat(body["port"]))
	if port <= 0 {
		fail(w, 400, "Invalid socks5 port")
		return
	}
	timeout := int(toFloat(body["timeoutMs"]))
	if timeout <= 0 {
		timeout = 8000
	}
	source := strings.TrimSpace(mustStr(body["source"]))
	username := strings.TrimSpace(mustStr(body["username"]))
	password := strings.TrimSpace(mustStr(body["password"]))
	proxyType := strings.ToLower(strings.TrimSpace(mustStr(body["type"])))
	if proxyType == "" {
		proxyType = strings.ToLower(strings.TrimSpace(mustStr(body["protocol"])))
	}
	if proxyType != "http" {
		proxyType = "socks"
	}

	var ip string
	var err error
	if proxyType == "http" {
		ip, err = fetchIPViaHTTP(host, port, source, timeout, username, password)
	} else {
		ip, err = fetchIPViaSocks(host, port, source, timeout, username, password)
	}
	if err != nil {
		fail(w, http.StatusBadGateway, "查询出口 IP 失败："+err.Error())
		return
	}
	ok(w, map[string]any{"ok": true, "ip": ip, "source": source, "type": proxyType})
}

func (a *App) handleRuntimeGenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	a.mu.RLock()
	generated := buildSingBoxConfig(a.cfg, a.subState)
	a.mu.RUnlock()
	_ = writeJSON(filepath.Join(a.runtimeDir, "sing-box.json"), generated)
	ok(w, map[string]any{"ok": true, "path": filepath.Join("internal", "runtime", "sing-box.json"), "generated": generated})
}

func (a *App) handleRuntimeStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	a.mu.Lock()
	if err := a.startRuntimeLocked(); err != nil {
		a.mu.Unlock()
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	payload, err := json.Marshal(a.runtimeInfo)
	a.mu.Unlock()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	okBytes(w, payload)
}

func (a *App) startRuntimeLocked() error {
	return a.startRuntimeLockedWithRestartReset(true)
}

func (a *App) startRuntimeLockedWithRestartReset(resetRestartAttempts bool) error {
	if err := ensureNodesLoaded(a.cfg, a.subState); err != nil {
		return err
	}
	generated := buildSingBoxConfig(a.cfg, a.subState)
	cfgPath := filepath.Join(a.runtimeDir, "sing-box.json")
	_ = writeJSON(cfgPath, generated)
	if a.proc != nil && a.proc.Process != nil {
		_ = a.proc.Process.Kill()
		a.proc = nil
		a.procDone = nil
	}
	bin, err := a.resolveSingBoxBinaryPathLocked()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, "run", "-c", cfgPath)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("create sing-box stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("create sing-box stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	a.manualStopRequested = false
	a.recordRuntimeStartedLocked(time.Now(), resetRestartAttempts)
	done := make(chan struct{})
	a.proc = cmd
	a.procDone = done
	a.runtimeInfo["state"] = "running"
	a.runtimeInfo["running"] = true
	a.appendRuntimeLog("sing-box started")
	go a.captureLogs(stdout)
	go a.captureLogs(stderr)
	go func(c *exec.Cmd, ch chan struct{}) {
		defer close(ch)
		waitErr := c.Wait()
		a.mu.Lock()
		if a.proc == c {
			a.proc = nil
			a.procDone = nil
			a.runtimeInfo["state"] = "stopped"
			a.runtimeInfo["running"] = false
			if waitErr != nil {
				a.appendRuntimeLog("sing-box exited with error: " + waitErr.Error())
			} else {
				a.appendRuntimeLog("sing-box exited")
			}
			if !a.manualStopRequested {
				runDuration := time.Since(a.runtimeStartedAt)
				attempt, delay := nextAutoRestart(a.autoRestartAttempts, runDuration)
				a.autoRestartAttempts = attempt
				a.appendRuntimeLog(fmt.Sprintf("runtime stopped unexpectedly, auto-restart in %ds (attempt %d)", int(delay/time.Second), attempt))
				go a.autoRestartAfter(delay)
			}
		}
		a.mu.Unlock()
	}(cmd, done)
	return nil
}

func (a *App) autoRestartAfter(delay time.Duration) {
	time.Sleep(delay)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.proc != nil || a.manualStopRequested {
		return
	}
	if err := a.startRuntimeLockedWithRestartReset(false); err != nil {
		attempt, nextDelay := nextAutoRestart(a.autoRestartAttempts, 0)
		a.autoRestartAttempts = attempt
		a.appendRuntimeLog(fmt.Sprintf("auto restart failed: %v; retry in %ds (attempt %d)", err, int(nextDelay/time.Second), attempt))
		go a.autoRestartAfter(nextDelay)
	}
}

func (a *App) recordRuntimeStartedLocked(now time.Time, resetRestartAttempts bool) {
	if resetRestartAttempts {
		a.autoRestartAttempts = 0
	}
	a.runtimeStartedAt = now
}

func nextAutoRestart(previousAttempts int, runDuration time.Duration) (int, time.Duration) {
	if previousAttempts < 0 || runDuration >= autoRestartStablePeriod {
		previousAttempts = 0
	}
	attempt := previousAttempts + 1
	delay := 2 * time.Second
	for i := 1; i < attempt && delay < maxAutoRestartDelay; i++ {
		delay *= 2
		if delay > maxAutoRestartDelay {
			delay = maxAutoRestartDelay
		}
	}
	return attempt, delay
}

func (a *App) handleRuntimeStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	a.mu.Lock()
	a.manualStopRequested = true
	a.autoRestartAttempts = 0
	if a.proc != nil && a.proc.Process != nil {
		_ = a.proc.Process.Kill()
		a.proc = nil
		a.procDone = nil
	}
	a.runtimeInfo["state"] = "stopped"
	a.runtimeInfo["running"] = false
	a.appendRuntimeLog("runtime stop requested")
	payload, err := json.Marshal(a.runtimeInfo)
	a.mu.Unlock()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	okBytes(w, payload)
}

func (a *App) handleRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	a.mu.RLock()
	payload, err := json.Marshal(a.runtimeInfo)
	a.mu.RUnlock()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	okBytes(w, payload)
}

func (a *App) handleRuntimeGenerated(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	p := filepath.Join(a.runtimeDir, "sing-box.json")
	b, err := os.ReadFile(p)
	if err != nil {
		ok(w, map[string]any{})
		return
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		ok(w, map[string]any{})
		return
	}
	ok(w, v)
}

func (a *App) handleKernelArch(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodPost:
		arch := detectPlatform()
		if r.Method == http.MethodPost {
			var body map[string]any
			if err := decodeJSON(r.Body, &body); err != nil {
				failDecodeJSON(w, err)
				return
			}
			if suffix := strings.TrimSpace(mustStr(body["assetSuffix"])); suffix != "" {
				selected, err := resolvePlatformFromSuffix(suffix)
				if err != nil {
					fail(w, http.StatusBadRequest, err.Error())
					return
				}
				arch = selected
			}
		}
		prevSuffix := mustStr(a.activePlatform()["assetSuffix"])
		if err := writeJSON(filepath.Join(a.dataDir, "architecture-info.json"), arch); err != nil {
			fail(w, http.StatusInternalServerError, "保存架构信息失败: "+err.Error())
			return
		}
		archChanged := prevSuffix != "" && prevSuffix != mustStr(arch["assetSuffix"])
		if r.Method == http.MethodPost {
			if archChanged {
				a.mu.Lock()
				a.releaseList = []any{}
				a.mu.Unlock()
				_ = writeJSON(filepath.Join(a.dataDir, "release-list.json"), []any{})
			}
			if latest, err := getLatestReleaseWithContext(r.Context(), arch); err == nil {
				a.mu.Lock()
				a.plannedKernel = latest
				err = writeJSON(filepath.Join(a.dataDir, "planned-kernel-info.json"), latest)
				a.mu.Unlock()
				if err != nil {
					fail(w, http.StatusInternalServerError, "保存计划内核信息失败: "+err.Error())
					return
				}
			}
		}
		kernel := a.kernelStatus()
		a.mu.RLock()
		payload, err := json.Marshal(map[string]any{"architecture": arch, "stored": true, "plannedKernel": a.plannedKernel, "kernel": kernel})
		a.mu.RUnlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (a *App) handleKernelStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	ok(w, a.kernelStatus())
}

func (a *App) handleKernelReleases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	a.mu.RLock()
	if len(a.releaseList) > 0 {
		payload, err := json.Marshal(a.releaseList)
		a.mu.RUnlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
		return
	}
	a.mu.RUnlock()
	releases, err := listReleasesWithContext(r.Context(), a.activePlatform())
	if err != nil {
		a.mu.RLock()
		payload, marshalErr := json.Marshal(a.releaseList)
		a.mu.RUnlock()
		if marshalErr != nil {
			fail(w, http.StatusInternalServerError, marshalErr.Error())
			return
		}
		okBytes(w, payload)
		return
	}
	a.mu.Lock()
	a.releaseList = releases
	_ = writeJSON(filepath.Join(a.dataDir, "release-list.json"), releases)
	a.mu.Unlock()
	ok(w, releases)
}

func (a *App) handleKernelReleasesUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	releases, err := listReleasesWithContext(r.Context(), a.activePlatform())
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.mu.Lock()
	a.releaseList = releases
	_ = writeJSON(filepath.Join(a.dataDir, "release-list.json"), releases)
	if len(releases) > 0 {
		if planned, ok := releases[0].(map[string]any); ok {
			a.plannedKernel = planned
			_ = writeJSON(filepath.Join(a.dataDir, "planned-kernel-info.json"), planned)
		}
	}
	payload, marshalErr := json.Marshal(map[string]any{"releaseList": releases, "plannedKernel": a.plannedKernel})
	a.mu.Unlock()
	if marshalErr != nil {
		fail(w, http.StatusInternalServerError, marshalErr.Error())
		return
	}
	okBytes(w, payload)
}

func (a *App) handleKernelPlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	version := mustStr(body["version"])
	a.mu.Lock()
	for _, item := range a.releaseList {
		planned, ok := item.(map[string]any)
		if ok && mustStr(planned["version"]) == version {
			a.plannedKernel = planned
			_ = writeJSON(filepath.Join(a.dataDir, "planned-kernel-info.json"), planned)
			payload, err := json.Marshal(planned)
			a.mu.Unlock()
			if err != nil {
				fail(w, http.StatusInternalServerError, err.Error())
				return
			}
			okBytes(w, payload)
			return
		}
	}
	a.mu.Unlock()
	fail(w, http.StatusNotFound, "Requested kernel version not found")
}

func (a *App) handleKernelDownload(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.mu.RLock()
		payload, err := json.Marshal(a.downloadState)
		a.mu.RUnlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		okBytes(w, payload)
	case http.MethodPost:
		a.mu.Lock()
		if getBool(a.downloadState, "active", false) {
			a.mu.Unlock()
			fail(w, http.StatusConflict, "A kernel download is already active")
			return
		}
		planned := cloneMap(a.plannedKernel)
		if len(planned) == 0 {
			a.mu.Unlock()
			fail(w, http.StatusBadRequest, "No planned kernel selected")
			return
		}
		a.downloadState = map[string]any{"active": true, "steps": []any{}, "progress": map[string]any{"percent": 0, "stage": "prepare", "message": "preparing"}, "updatedAt": time.Now().Format(time.RFC3339)}
		a.pushDownloadStepLocked("prepare", "Prepared download workspace", map[string]any{})
		a.mu.Unlock()
		result, err := a.downloadKernel(r.Context(), planned)
		if err != nil {
			a.mu.Lock()
			a.downloadState = map[string]any{"active": false, "steps": []any{map[string]any{"stage": "error", "message": err.Error()}}, "progress": map[string]any{"percent": nil, "stage": "error", "message": err.Error()}, "updatedAt": time.Now().Format(time.RFC3339)}
			a.mu.Unlock()
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		kernel := a.kernelStatus()
		a.mu.Lock()
		a.downloadState = map[string]any{"active": false, "steps": []any{map[string]any{"stage": "done", "message": "Kernel installation completed"}}, "progress": map[string]any{"percent": 100, "stage": "done", "message": "Kernel installation completed"}, "updatedAt": time.Now().Format(time.RFC3339)}
		payload, marshalErr := json.Marshal(map[string]any{"result": result, "kernel": kernel, "download": a.downloadState})
		a.mu.Unlock()
		if marshalErr != nil {
			fail(w, http.StatusInternalServerError, marshalErr.Error())
			return
		}
		okBytes(w, payload)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

func (a *App) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, "GET, HEAD")
		return
	}
	p := r.URL.Path
	if strings.HasPrefix(p, "/api/") {
		fail(w, 404, "API route not found")
		return
	}
	if p == "/" {
		p = "/index.html"
	}
	clean := strings.TrimPrefix(path.Clean(p), "/")
	var (
		b   []byte
		err error
	)
	if a.staticFS != nil {
		b, err = fs.ReadFile(a.staticFS, clean)
	} else {
		full := filepath.Join(a.publicDir, filepath.FromSlash(clean))
		rel, relErr := filepath.Rel(a.publicDir, full)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			http.Error(w, "Forbidden", 403)
			return
		}
		b, err = os.ReadFile(full)
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := "text/plain; charset=utf-8"
	switch filepath.Ext(clean) {
	case ".html":
		ct = "text/html; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	case ".js":
		ct = "application/javascript; charset=utf-8"
	}
	w.Header().Set("content-type", ct)
	_, _ = w.Write(b)
}

func (a *App) kernelStatus() map[string]any {
	exe := "sing-box"
	if runtime.GOOS == "windows" {
		exe = "sing-box.exe"
	}
	p := filepath.Join(a.binDir, exe)
	_, err := os.Stat(p)
	installed := err == nil
	var releaseInfo any = nil
	verFile := filepath.Join(a.binDir, "sing-box-version.json")
	if b, err := os.ReadFile(verFile); err == nil {
		var tmp any
		if json.Unmarshal(b, &tmp) == nil {
			releaseInfo = tmp
		}
	}
	return map[string]any{"installed": installed, "binaryPath": p, "platform": detectPlatform(), "releaseInfo": releaseInfo}
}

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

func (a *App) appendRuntimeLog(msg string) {
	clean := stripANSI(msg)
	logs := getStringSlice(a.runtimeInfo, "logs")
	logs = append(logs, time.Now().Format(time.RFC3339)+" "+clean)
	if len(logs) > 1000 {
		logs = logs[len(logs)-1000:]
	}
	a.runtimeInfo["logs"] = logs
}

func (a *App) captureLogs(r io.ReadCloser) {
	defer r.Close()
	buf := make([]byte, 4096)
	acc := make([]byte, 0, maxRuntimeLogLineBytes)
	truncated := false

	flush := func() {
		lineBytes := bytes.TrimSpace(acc)
		if truncated {
			contentLimit := maxRuntimeLogLineBytes - len(runtimeLogTruncatedSuffix)
			if len(lineBytes) > contentLimit {
				lineBytes = lineBytes[:contentLimit]
			}
			lineBytes = append(append([]byte(nil), lineBytes...), runtimeLogTruncatedSuffix...)
		}
		line := strings.TrimSpace(stripANSI(strings.ToValidUTF8(string(lineBytes), "?")))
		if line != "" {
			a.mu.Lock()
			a.appendRuntimeLog(line)
			a.mu.Unlock()
		}
		acc = acc[:0]
		truncated = false
	}

	appendSegment := func(segment []byte) {
		remaining := maxRuntimeLogLineBytes - len(acc)
		if remaining > 0 {
			if len(segment) <= remaining {
				acc = append(acc, segment...)
				return
			}
			acc = append(acc, segment[:remaining]...)
		}
		if len(segment) > remaining {
			truncated = true
		}
	}

	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			for len(chunk) > 0 {
				separator := bytes.IndexAny(chunk, "\r\n")
				if separator < 0 {
					appendSegment(chunk)
					break
				}
				appendSegment(chunk[:separator])
				flush()
				chunk = bytes.TrimLeft(chunk[separator+1:], "\r\n")
			}
		}
		if readErr != nil {
			flush()
			return
		}
	}
}

func resolveManagedPath(rootDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(rootDir, filepath.FromSlash(p))
}

func (a *App) handleNodesEgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var body map[string]any
	if err := decodeJSON(r.Body, &body); err != nil {
		failDecodeJSON(w, err)
		return
	}
	tags := []string{}
	for _, t := range getSlice(body, "tags") {
		s := strings.TrimSpace(mustStr(t))
		if s != "" {
			tags = append(tags, s)
		}
	}
	if len(tags) == 0 {
		fail(w, 400, "Missing node tags")
		return
	}
	timeout := int(toFloat(body["timeoutMs"]))
	if timeout <= 0 {
		timeout = 5000
	}

	a.mu.RLock()
	cfg := cloneMap(a.cfg)
	a.mu.RUnlock()
	host, port, err := pickProxySocksPort(cfg)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}

	results := map[string]any{}
	for _, tag := range tags {
		if r.Context().Err() != nil {
			break
		}
		if err := clashSelectProxyWithContext(r.Context(), "proxy", tag, timeout); err != nil {
			results[tag] = map[string]any{"ok": false, "error": err.Error()}
			continue
		}
		timer := time.NewTimer(120 * time.Millisecond)
		select {
		case <-r.Context().Done():
			timer.Stop()
		case <-timer.C:
		}
		if r.Context().Err() != nil {
			break
		}
		ip, ipErr := fetchIPViaSocks(host, port, "", timeout)
		if ipErr != nil {
			results[tag] = map[string]any{"ok": false, "error": ipErr.Error()}
			continue
		}
		results[tag] = map[string]any{"ok": true, "egressIP": ip}
	}
	ok(w, map[string]any{"ok": true, "results": results})
}

func ensureNodesLoaded(cfg, sub map[string]any) error {
	if len(getSlice(sub, "nodes")) == 0 && len(getSlice(getMap(cfg, "nodeRegistry"), "manualNodes")) == 0 {
		return fmt.Errorf("没有可用节点，请先更新订阅或添加手动节点。")
	}
	return nil
}

func (a *App) resolveSingBoxBinaryPathLocked() (string, error) {
	configured := resolveManagedPath(a.rootDir, getString(getMap(a.cfg, "app"), "singBoxBinary", ""))
	if configured != "" {
		if _, err := os.Stat(configured); err == nil {
			return configured, nil
		}
	}
	ks := a.kernelStatus()
	installed := mustStr(ks["binaryPath"])
	if installed != "" {
		if _, err := os.Stat(installed); err == nil {
			appCfg := getMap(a.cfg, "app")
			appCfg["singBoxBinary"] = filepath.ToSlash(filepath.Join("internal", "bin", filepath.Base(installed)))
			a.cfg["app"] = appCfg
			_ = writeJSON(filepath.Join(a.dataDir, "app-config.json"), a.cfg)
			a.appendRuntimeLog("sing-box binary fallback to installed path: " + installed)
			return installed, nil
		}
	}
	return "", fmt.Errorf("sing-box binary not found. configured=%s, installed=%s", emptyIf(configured, "(empty)"), emptyIf(installed, "(none)"))
}

func emptyIf(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func defaultConfig() map[string]any {
	exe := filepath.ToSlash(filepath.Join("internal", "bin", map[bool]string{true: "sing-box.exe", false: "sing-box"}[runtime.GOOS == "windows"]))
	return map[string]any{
		"app":          map[string]any{"host": "0.0.0.0", "port": 18080, "singBoxBinary": exe, "autoStart": false, "autoConfigureOnSubscription": false, "logLevel": "info"},
		"subscription": map[string]any{"url": "", "urls": []any{}, "format": "raw", "userAgent": "sub2socks5/0.1.0", "refreshIntervalMinutes": 60, "headers": map[string]any{}},
		"dns":          map[string]any{"strategy": "prefer_ipv4", "remotePreset": "cloudflare", "remoteUrl": "https://cloudflare-dns.com/dns-query", "bootstrapServer": "1.1.1.1"},
		"routing":      map[string]any{"routeFinal": "proxy", "autoDetectInterface": true, "ruleSetUrls": []any{}, "rules": []any{map[string]any{"action": "sniff"}}},
		"nodeRegistry": map[string]any{"manualNodes": []any{}, "groups": []any{}, "chains": []any{}, "disabledSubscriptionTags": []any{}},
		"runtimeState": map[string]any{"fallbackGroups": map[string]any{}},
		"ports":        []any{map[string]any{"tag": "default-socks", "listen": "127.0.0.1", "port": 18081, "target": "proxy", "sniff": true}},
	}
}

func normalizeAppConfig(cfg map[string]any) (map[string]any, bool) {
	if cfg == nil {
		return defaultConfig(), true
	}
	changed := false

	nr, ok := cfg["nodeRegistry"].(map[string]any)
	if !ok {
		nr = map[string]any{"manualNodes": []any{}, "groups": []any{}, "chains": []any{}, "disabledSubscriptionTags": []any{}}
		cfg["nodeRegistry"] = nr
		changed = true
	}

	groups := getSlice(nr, "groups")
	normalizedGroups := make([]any, 0, len(groups))
	for _, item := range groups {
		group, ok := item.(map[string]any)
		if !ok {
			normalizedGroups = append(normalizedGroups, item)
			continue
		}
		strategy := strings.TrimSpace(strings.ToLower(mustStr(group["strategy"])))
		switch strategy {
		case "", "rotate", "loadbalance":
			group["strategy"] = "urltest"
			changed = true
		case "url-test":
			group["strategy"] = "urltest"
			changed = true
		case "urltest", "fallback":
			if mustStr(group["strategy"]) != strategy {
				group["strategy"] = strategy
				changed = true
			}
		default:
			group["strategy"] = "urltest"
			changed = true
		}
		normalizedGroups = append(normalizedGroups, group)
	}
	nr["groups"] = normalizedGroups

	if runtimeState, ok := cfg["runtimeState"].(map[string]any); ok {
		if _, exists := runtimeState["rotateGroups"]; exists {
			delete(runtimeState, "rotateGroups")
			changed = true
		}
	}

	return cfg, changed
}
