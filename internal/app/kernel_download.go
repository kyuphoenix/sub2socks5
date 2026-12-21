package app

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func listReleases(platform map[string]any) ([]any, error) {
	return listReleasesWithContext(context.Background(), platform)
}

const maxGitHubReleasesBodyBytes int64 = 16 << 20

func listReleasesWithContext(ctx context.Context, platform map[string]any) ([]any, error) {
	req, err := newGitHubRequest(http.MethodGet, "https://api.github.com/repos/SagerNet/sing-box/releases?per_page=30")
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Failed to fetch sing-box releases: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubReleasesBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxGitHubReleasesBodyBytes {
		return nil, fmt.Errorf("GitHub releases response exceeds %d MiB", maxGitHubReleasesBodyBytes>>20)
	}
	var raw []map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := []any{}
	suffix := mustStr(platform["assetSuffix"])
	for _, rel := range raw {
		if getBool(rel, "draft", false) {
			continue
		}
		assets, _ := rel["assets"].([]any)
		asset := pickAsset(assets, suffix)
		if asset == nil {
			continue
		}
		version := mustStr(rel["tag_name"])
		isPre := getBool(rel, "prerelease", false)
		if !isPre {
			lowerVer := strings.ToLower(version)
			if strings.Contains(lowerVer, "alpha") || strings.Contains(lowerVer, "beta") || strings.Contains(lowerVer, "rc") {
				isPre = true
			}
		}
		out = append(out, map[string]any{
			"version":     version,
			"name":        mustStr(rel["name"]),
			"prerelease":  isPre,
			"publishedAt": mustStr(rel["published_at"]),
			"assetName":   mustStr(asset["name"]),
			"downloadUrl": mustStr(asset["browser_download_url"]),
			"size":        int(toFloat(asset["size"])),
			"platform":    platform,
		})
	}
	return out, nil
}

func getLatestRelease(platform map[string]any) (map[string]any, error) {
	return getLatestReleaseWithContext(context.Background(), platform)
}

func getLatestReleaseWithContext(ctx context.Context, platform map[string]any) (map[string]any, error) {
	req, err := newGitHubRequest(http.MethodGet, "https://api.github.com/repos/SagerNet/sing-box/releases/latest")
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Failed to fetch sing-box latest release: HTTP %d", resp.StatusCode)
	}
	var rel map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	assets, _ := rel["assets"].([]any)
	suffix := mustStr(platform["assetSuffix"])
	asset := pickAsset(assets, suffix)
	if asset == nil {
		return nil, fmt.Errorf("No asset found for %s", suffix)
	}
	return map[string]any{
		"version":     mustStr(rel["tag_name"]),
		"publishedAt": mustStr(rel["published_at"]),
		"assetName":   mustStr(asset["name"]),
		"downloadUrl": mustStr(asset["browser_download_url"]),
		"size":        int(toFloat(asset["size"])),
		"platform":    platform,
	}, nil
}

func newGitHubRequest(method, rawURL string) (*http.Request, error) {
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("user-agent", "sub2socks5-go/0.1.0")
	req.Header.Set("accept", "application/vnd.github+json")
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		req.Header.Set("authorization", "Bearer "+token)
	}
	return req, nil
}

func pickAsset(assets []any, suffix string) map[string]any {
	for _, a := range assets {
		m, ok := a.(map[string]any)
		if !ok {
			continue
		}
		name := strings.ToLower(mustStr(m["name"]))
		if strings.Contains(name, strings.ToLower(suffix)) && (strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".tar.gz")) && !strings.Contains(name, "lite") {
			if strings.Contains(name, "legacy") || strings.Contains(name, "windows-7") {
				continue
			}
			return m
		}
	}
	for _, a := range assets {
		m, ok := a.(map[string]any)
		if !ok {
			continue
		}
		name := strings.ToLower(mustStr(m["name"]))
		if strings.Contains(name, strings.ToLower(suffix)) && (strings.HasSuffix(name, ".zip") || strings.HasSuffix(name, ".tar.gz")) {
			return m
		}
	}
	return nil
}

func newKernelDownloadClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext
	transport.TLSHandshakeTimeout = 15 * time.Second
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.ExpectContinueTimeout = time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{
		Transport: transport,
		Timeout:   kernelDownloadTimeout,
	}
}

type downloadProgressLimiter struct {
	lastAt    time.Time
	lastBytes int64
}

func (l *downloadProgressLimiter) shouldReport(now time.Time, downloaded int64, force bool) bool {
	if downloaded <= l.lastBytes {
		return false
	}
	if !force && downloaded-l.lastBytes < kernelDownloadProgressBytes && now.Sub(l.lastAt) < kernelDownloadProgressInterval {
		return false
	}
	l.lastAt = now
	l.lastBytes = downloaded
	return true
}

func downloadKernelArchive(
	ctx context.Context,
	client *http.Client,
	urlStr string,
	archivePath string,
	expectedSize int64,
	maxBytes int64,
	idleTimeout time.Duration,
	onProgress func(downloaded, total int64),
) (int64, error) {
	if maxBytes <= 0 {
		return 0, fmt.Errorf("kernel archive maximum size must be positive")
	}
	if idleTimeout <= 0 {
		return 0, fmt.Errorf("kernel download idle timeout must be positive")
	}

	requestCtx, cancel := context.WithCancel(ctx)
	activity := make(chan struct{}, 1)
	idleTimedOut := make(chan struct{})
	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)
		timer := time.NewTimer(idleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-activity:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				close(idleTimedOut)
				cancel()
				return
			case <-requestCtx.Done():
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-watchdogDone
	}()
	signalActivity := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, urlStr, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("user-agent", "sub2socks5-go/0.1.0")
	resp, err := client.Do(req)
	if err != nil {
		select {
		case <-idleTimedOut:
			return 0, fmt.Errorf("kernel download stalled for %s", idleTimeout)
		default:
			return 0, err
		}
	}
	defer resp.Body.Close()
	signalActivity()
	if resp.StatusCode >= http.StatusBadRequest {
		return 0, fmt.Errorf("failed to download sing-box: HTTP %d", resp.StatusCode)
	}

	total := resp.ContentLength
	if total <= 0 {
		total = expectedSize
	}
	if total > maxBytes {
		return 0, fmt.Errorf("kernel archive size %d exceeds maximum %d bytes", total, maxBytes)
	}

	f, err := os.Create(archivePath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, 64*1024)
	var downloaded int64
	limiter := downloadProgressLimiter{lastAt: time.Now()}
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			signalActivity()
			if downloaded+int64(n) > maxBytes {
				return downloaded, fmt.Errorf("kernel archive exceeds maximum %d bytes", maxBytes)
			}
			written, writeErr := f.Write(buf[:n])
			if writeErr != nil {
				return downloaded, writeErr
			}
			if written != n {
				return downloaded, io.ErrShortWrite
			}
			downloaded += int64(n)
			if onProgress != nil && limiter.shouldReport(time.Now(), downloaded, false) {
				onProgress(downloaded, total)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			select {
			case <-idleTimedOut:
				return downloaded, fmt.Errorf("kernel download stalled for %s", idleTimeout)
			default:
				return downloaded, readErr
			}
		}
	}
	if onProgress != nil && limiter.shouldReport(time.Now(), downloaded, true) {
		onProgress(downloaded, total)
	}
	if err := f.Close(); err != nil {
		return downloaded, err
	}
	return downloaded, nil
}

func (a *App) downloadKernel(ctx context.Context, release map[string]any) (map[string]any, error) {
	urlStr := mustStr(release["downloadUrl"])
	assetName := mustStr(release["assetName"])
	if urlStr == "" || assetName == "" {
		return nil, fmt.Errorf("Missing release information for download")
	}
	tmpDir, err := os.MkdirTemp("", "sub2socks5-go-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	archivePath := filepath.Join(tmpDir, assetName)
	a.mu.Lock()
	a.pushDownloadStepLocked("prepare", "Download workspace ready", map[string]any{"assetName": assetName})
	a.mu.Unlock()
	expectedSize := int64(toFloat(release["size"]))
	downloadCtx, cancel := context.WithTimeout(ctx, kernelDownloadTimeout)
	defer cancel()
	_, err = downloadKernelArchive(
		downloadCtx,
		newKernelDownloadClient(),
		urlStr,
		archivePath,
		expectedSize,
		maxKernelArchiveBytes,
		kernelDownloadIdleTimeout,
		func(downloaded, total int64) {
			percent := any(nil)
			if total > 0 {
				percent = float64(downloaded) / float64(total) * 100
				if percent.(float64) > 100 {
					percent = float64(100)
				}
			}
			a.mu.Lock()
			a.pushDownloadStepLocked("download", "Downloading kernel archive", map[string]any{
				"downloadedBytes": downloaded,
				"totalBytes":      total,
				"percent":         percent,
				"threads":         1,
			})
			a.mu.Unlock()
		},
	)
	if err != nil {
		return nil, err
	}
	extractDir := filepath.Join(tmpDir, "extract")
	_ = os.MkdirAll(extractDir, 0o755)
	a.mu.Lock()
	a.pushDownloadStepLocked("extract", "Extracting kernel archive", map[string]any{"archivePath": archivePath})
	a.mu.Unlock()
	if strings.HasSuffix(strings.ToLower(assetName), ".zip") {
		if err := extractZip(archivePath, extractDir); err != nil {
			return nil, err
		}
	} else if strings.HasSuffix(strings.ToLower(assetName), ".tar.gz") {
		if err := extractTarGz(archivePath, extractDir); err != nil {
			return nil, err
		}
	} else {
		return nil, fmt.Errorf("Unsupported archive format: %s", assetName)
	}
	exe := mustStr(getMap(release, "platform")["executableName"])
	binSource, err := findBinaryFile(extractDir, exe)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.pushDownloadStepLocked("search", "Locating executable file", map[string]any{"executableName": exe})
	a.mu.Unlock()
	binTarget := filepath.Join(a.binDir, exe)
	stoppedRunning := a.stopRuntimeForKernelReplace()
	if err := replaceFileAtomic(binSource, binTarget, 0o755); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.pushDownloadStepLocked("install", "Installing kernel binary", map[string]any{"binaryTarget": binTarget, "stoppedRunning": stoppedRunning})
	a.mu.Unlock()
	_ = writeJSON(filepath.Join(a.binDir, "sing-box-version.json"), release)
	a.mu.Lock()
	appCfg := getMap(a.cfg, "app")
	appCfg["singBoxBinary"] = filepath.ToSlash(filepath.Join("internal", "bin", exe))
	a.cfg["app"] = appCfg
	_ = writeJSON(filepath.Join(a.dataDir, "app-config.json"), a.cfg)
	a.mu.Unlock()
	doneMsg := "Kernel installation completed"
	if stoppedRunning {
		doneMsg = "Kernel installation completed (running sing-box was stopped)"
	}
	a.mu.Lock()
	a.pushDownloadStepLocked("done", doneMsg, map[string]any{"binaryPath": filepath.ToSlash(filepath.Join("internal", "bin", exe)), "stoppedRunning": stoppedRunning, "percent": 100})
	a.mu.Unlock()
	return map[string]any{
		"ok":             true,
		"binaryPath":     filepath.ToSlash(filepath.Join("internal", "bin", exe)),
		"version":        release["version"],
		"assetName":      assetName,
		"stoppedRunning": stoppedRunning,
	}, nil
}

func (a *App) stopRuntimeForKernelReplace() bool {
	a.mu.Lock()
	cmd := a.proc
	done := a.procDone
	if cmd == nil || cmd.Process == nil {
		a.mu.Unlock()
		return false
	}
	a.manualStopRequested = true
	a.autoRestartAttempts = 0
	_ = cmd.Process.Kill()
	a.proc = nil
	a.procDone = nil
	a.runtimeInfo["state"] = "stopped"
	a.runtimeInfo["running"] = false
	a.appendRuntimeLog("stopping sing-box before replacing kernel binary")
	a.mu.Unlock()

	if done != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	} else {
		time.Sleep(300 * time.Millisecond)
	}
	return true
}

func replaceFileAtomic(srcPath, dstPath string, mode os.FileMode) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(dir, ".tmp-replace-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}

	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if err := os.Rename(tmpName, dstPath); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(200 * time.Millisecond)
	}
	cleanup()
	return fmt.Errorf("replace binary %s: %w", dstPath, lastErr)
}

func urlEscapePath(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), " ", "%20")
}

func findAppBinaryFile(root, osName string) (string, error) {
	var found string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		name := strings.ToLower(info.Name())
		if osName == "windows" {
			if strings.HasSuffix(name, ".exe") {
				found = p
				return io.EOF
			}
			return nil
		}
		if strings.Contains(name, "sub2socks5") {
			found = p
			return io.EOF
		}
		return nil
	})
	if found != "" {
		return found, nil
	}
	return "", fmt.Errorf("executable not found in extracted archive")
}

func replaceSelfExecutable(exePath, newBinPath string) error {
	if runtime.GOOS != "windows" {
		return replaceFileAtomic(newBinPath, exePath, 0o755)
	}
	dir := filepath.Dir(exePath)
	src, err := os.Open(newBinPath)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(dir, ".tmp-self-update-*.exe")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}

	backupPath := exePath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(exePath, backupPath); err != nil {
		cleanup()
		return fmt.Errorf("backup running executable: %w", err)
	}
	if err := os.Rename(tmpName, exePath); err != nil {
		_ = os.Rename(backupPath, exePath)
		cleanup()
		return fmt.Errorf("install updated executable: %w", err)
	}
	return nil
}

func (a *App) pushDownloadStepLocked(stage, message string, details map[string]any) {
	step := map[string]any{"stage": stage, "message": message, "details": details, "time": time.Now().Format(time.RFC3339)}
	steps := getSlice(a.downloadState, "steps")
	steps = append(steps, step)
	if len(steps) > 200 {
		steps = steps[len(steps)-200:]
	}
	a.downloadState["steps"] = steps
	progress := map[string]any{
		"percent":         details["percent"],
		"stage":           stage,
		"message":         message,
		"downloadedBytes": details["downloadedBytes"],
		"totalBytes":      details["totalBytes"],
		"threads":         details["threads"],
	}
	a.downloadState["progress"] = progress
	a.downloadState["updatedAt"] = step["time"]
}

func safeExtractPath(extractDir, entryName string) (string, error) {
	cleanBase, err := filepath.Abs(extractDir)
	if err != nil {
		return "", err
	}
	dest := filepath.Join(cleanBase, filepath.Clean(entryName))
	rel, err := filepath.Rel(cleanBase, dest)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive entry path: %s", entryName)
	}
	return dest, nil
}

func writeExtractedFile(dest string, src io.Reader, maxBytes int64) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(out, io.LimitReader(src, maxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dest)
		return copyErr
	}
	if written > maxBytes {
		_ = os.Remove(dest)
		return fmt.Errorf("extracted file exceeds maximum %d bytes: %s", maxBytes, dest)
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return closeErr
	}
	return nil
}

func extractZip(archivePath, extractDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		dest, err := safeExtractPath(extractDir, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		writeErr := writeExtractedFile(dest, rc, maxKernelArchiveBytes)
		_ = rc.Close()
		if writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func extractTarGz(archivePath, extractDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		dest, err := safeExtractPath(extractDir, hdr.Name)
		if err != nil {
			return err
		}
		if hdr.FileInfo().IsDir() {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := writeExtractedFile(dest, tr, maxKernelArchiveBytes); err != nil {
			return err
		}
	}
	return nil
}

func findBinaryFile(root, name string) (string, error) {
	var found string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() && info.Name() == name {
			found = path
			return io.EOF
		}
		return nil
	})
	if err == io.EOF && found != "" {
		return found, nil
	}
	if found != "" {
		return found, nil
	}
	return "", fmt.Errorf("Executable not found in archive: %s", name)
}

var supportedPlatformSuffixes = map[string][2]string{
	"windows-amd64": {"windows", "amd64"},
	"windows-arm64": {"windows", "arm64"},
	"linux-amd64":   {"linux", "amd64"},
	"linux-arm64":   {"linux", "arm64"},
	"darwin-amd64":  {"darwin", "amd64"},
	"darwin-arm64":  {"darwin", "arm64"},
}

func resolvePlatformFromSuffix(assetSuffix string) (map[string]any, error) {
	key := strings.ToLower(strings.TrimSpace(assetSuffix))
	pair, ok := supportedPlatformSuffixes[key]
	if !ok {
		return nil, fmt.Errorf("unsupported architecture suffix: %s", assetSuffix)
	}
	osName, arch := pair[0], pair[1]
	exe := "sing-box"
	if osName == "windows" {
		exe = "sing-box.exe"
	}
	return map[string]any{
		"detectedAt":     time.Now().Format(time.RFC3339),
		"platform":       osName,
		"arch":           arch,
		"os":             osName,
		"archName":       arch,
		"assetSuffix":    key,
		"executableName": exe,
	}, nil
}

func (a *App) activePlatform() map[string]any {
	if a != nil && a.dataDir != "" {
		var saved map[string]any
		if err := readJSON(filepath.Join(a.dataDir, "architecture-info.json"), &saved); err == nil {
			if suffix := strings.TrimSpace(mustStr(saved["assetSuffix"])); suffix != "" {
				if _, ok := supportedPlatformSuffixes[strings.ToLower(suffix)]; ok {
					return saved
				}
			}
		}
	}
	return detectPlatform()
}

func detectPlatform() map[string]any {
	osName := map[string]string{"windows": "windows", "linux": "linux", "darwin": "darwin"}[runtime.GOOS]
	arch := map[string]string{"amd64": "amd64", "arm64": "arm64"}[runtime.GOARCH]
	if osName == "" || arch == "" {
		osName = runtime.GOOS
		arch = runtime.GOARCH
	}
	exe := "sing-box"
	if osName == "windows" {
		exe = "sing-box.exe"
	}
	return map[string]any{"detectedAt": time.Now().Format(time.RFC3339), "platform": runtime.GOOS, "arch": runtime.GOARCH, "os": osName, "archName": arch, "assetSuffix": osName + "-" + arch, "executableName": exe}
}
