package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func buildProxyDelayEndpoint(baseURL, tag, testURL string, timeoutMs int) string {
	return fmt.Sprintf("%s/proxies/%s/delay?url=%s&timeout=%d", strings.TrimRight(baseURL, "/"), url.PathEscape(tag), url.QueryEscape(testURL), timeoutMs)
}

func measureProxyDelay(tag, testURL string, timeoutMs int) (int, error) {
	return measureProxyDelayWithContext(context.Background(), tag, testURL, timeoutMs)
}

func measureProxyDelayWithContext(ctx context.Context, tag, testURL string, timeoutMs int) (int, error) {
	endpoint := buildProxyDelayEndpoint(clashAPIBaseURL, tag, testURL, timeoutMs)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	client := &http.Client{Timeout: time.Duration(timeoutMs+1500) * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		msg := strings.ToLower(err.Error())
		switch {
		case strings.Contains(msg, "connection refused"):
			return 0, fmt.Errorf("延迟测试控制接口未就绪（connection refused），请先确认 sing-box 已正常启动")
		case strings.Contains(msg, "timeout"):
			return 0, fmt.Errorf("延迟测试控制接口请求超时，请稍后重试")
		default:
			return 0, fmt.Errorf("延迟测试控制接口未就绪，请先确认 sing-box 已正常启动")
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		text := strings.TrimSpace(string(body))
		if text != "" {
			return 0, fmt.Errorf("HTTP %d: %s", resp.StatusCode, text)
		}
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return 0, err
	}
	delay := int(toFloat(data["delay"]))
	if delay < 0 {
		return 0, fmt.Errorf("No delay data")
	}
	return delay, nil
}

func waitForProxyDelayController(ctx context.Context, retryInterval time.Duration, probe func(context.Context) error) error {
	if retryInterval <= 0 {
		retryInterval = 100 * time.Millisecond
	}
	var lastErr error
	for {
		if err := probe(ctx); err == nil {
			return nil
		} else {
			lastErr = err
		}

		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if lastErr != nil {
				return fmt.Errorf("延迟测试控制接口启动超时: %w", lastErr)
			}
			return fmt.Errorf("延迟测试控制接口启动超时: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func probeProxyDelayController(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clashAPIBaseURL+"/version", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func fetchClashProxyDelayResults(ctx context.Context) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clashAPIBaseURL+"/proxies", nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: runtimeDelaySnapshotTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("clash api proxies: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxClashProxyResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxClashProxyResponseBytes {
		return nil, fmt.Errorf("clash api proxies response exceeds %d bytes", maxClashProxyResponseBytes)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	return parseClashProxyDelayResults(payload), nil
}

func parseClashProxyDelayResults(payload map[string]any) map[string]any {
	results := map[string]any{}
	for tag, rawProxy := range getMap(payload, "proxies") {
		proxy, ok := rawProxy.(map[string]any)
		if !ok {
			continue
		}
		history := getSlice(proxy, "history")
		if len(history) == 0 {
			continue
		}
		latest, ok := history[len(history)-1].(map[string]any)
		if !ok {
			continue
		}
		delay := int(toFloat(latest["delay"]))
		result := map[string]any{
			"ok":         delay > 0,
			"delay":      delay,
			"checkedAt":  mustStr(latest["time"]),
			"checkedTag": tag,
			"source":     "runtime",
		}
		if delay > 0 {
			result["text"] = fmt.Sprintf("%d ms", delay)
		} else {
			result["text"] = "失败"
			result["error"] = "sing-box 自动延迟测试失败"
		}
		results[tag] = result
	}
	return results
}

func (a *App) mergeNodeDelayResults(results map[string]any) map[string]any {
	incoming := cloneMap(nonNilMap(results))
	a.mu.Lock()
	if a.nodeDelayResults == nil {
		a.nodeDelayResults = map[string]any{}
	}
	allowedTags := a.currentNodeDelayTagsLocked()
	for tag := range a.nodeDelayResults {
		if !allowedTags[tag] {
			delete(a.nodeDelayResults, tag)
		}
	}
	for tag, result := range incoming {
		if !allowedTags[tag] {
			continue
		}
		if existing, exists := a.nodeDelayResults[tag]; exists && !shouldReplaceNodeDelayResult(existing, result) {
			continue
		}
		a.nodeDelayResults[tag] = result
	}
	snapshot := cloneMap(a.nodeDelayResults)
	a.mu.Unlock()
	return snapshot
}

func (a *App) currentNodeDelayTagsLocked() map[string]bool {
	tags := map[string]bool{}
	for _, item := range collectOutbounds(a.cfg, a.subState) {
		outbound, ok := item.(map[string]any)
		if !ok || mustStr(outbound["source"]) == "builtin" {
			continue
		}
		if tag := strings.TrimSpace(mustStr(outbound["tag"])); tag != "" {
			tags[tag] = true
		}
	}
	return tags
}

func shouldReplaceNodeDelayResult(existing, incoming any) bool {
	existingMap, existingOK := existing.(map[string]any)
	incomingMap, incomingOK := incoming.(map[string]any)
	if !incomingOK {
		return true
	}
	incomingTime, incomingTimeOK := parseNodeDelayCheckedAt(mustStr(incomingMap["checkedAt"]))
	if !existingOK {
		return true
	}
	existingTime, existingTimeOK := parseNodeDelayCheckedAt(mustStr(existingMap["checkedAt"]))
	switch {
	case incomingTimeOK && existingTimeOK:
		return !incomingTime.Before(existingTime)
	case incomingTimeOK:
		return true
	case existingTimeOK:
		return false
	default:
		return true
	}
}

func parseNodeDelayCheckedAt(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	return parsed, err == nil
}

func nonNilMap(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	return value
}

var defaultProxyDelayURLs = []string{
	"https://www.gstatic.com/generate_204",
	"https://www.google.com/generate_204",
	"https://cp.cloudflare.com/generate_204",
}

func proxyDelayCandidateURLs(requestedURL string) []string {
	requestedURL = strings.TrimSpace(requestedURL)
	if requestedURL != "" {
		return []string{requestedURL}
	}
	return append([]string(nil), defaultProxyDelayURLs...)
}

func firstSuccessfulProxyDelay(testURLs []string, measure func(testURL string) (int, error)) (int, string, error) {
	errorsByURL := make([]string, 0, len(testURLs))
	for _, testURL := range testURLs {
		delay, err := measure(testURL)
		if err == nil {
			return delay, testURL, nil
		}
		errorsByURL = append(errorsByURL, fmt.Sprintf("%s: %v", testURL, err))
	}
	if len(errorsByURL) == 0 {
		return 0, "", fmt.Errorf("没有可用的延迟测试地址")
	}
	return 0, "", fmt.Errorf("所有延迟测试地址均失败：%s", strings.Join(errorsByURL, "; "))
}

func pickProxySocksPort(cfg map[string]any) (string, int, error) {
	host := "127.0.0.1"
	port := 0
	for _, item := range getSlice(cfg, "ports") {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if mustStr(m["target"]) != "proxy" {
			continue
		}
		if h := strings.TrimSpace(mustStr(m["listen"])); h != "" {
			host = h
		}
		p := int(toFloat(m["port"]))
		if p > 0 {
			port = p
			break
		}
	}
	if port <= 0 {
		return "", 0, fmt.Errorf("no socks5 service targeting proxy found")
	}
	return host, port, nil
}

func clashSelectProxy(groupTag, selectedTag string, timeoutMs int) error {
	return clashSelectProxyWithContext(context.Background(), groupTag, selectedTag, timeoutMs)
}

func clashSelectProxyWithContext(ctx context.Context, groupTag, selectedTag string, timeoutMs int) error {
	endpoint := fmt.Sprintf("%s/proxies/%s", clashAPIBaseURL, url.PathEscape(groupTag))
	payload, _ := json.Marshal(map[string]any{"name": selectedTag})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	client := &http.Client{Timeout: time.Duration(timeoutMs+1500) * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("selector update failed: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

type egressIPTarget struct {
	id   string
	host string
	path string
}

func resolveEgressIPTargets(source string) ([]egressIPTarget, error) {
	targets := []egressIPTarget{
		{id: "api.ipify.org", host: "api.ipify.org", path: "/?format=text"},
		{id: "ipv4.icanhazip.com", host: "ipv4.icanhazip.com", path: "/"},
		{id: "ifconfig.me", host: "ifconfig.me", path: "/ip"},
		{id: "ip.sb", host: "api.ip.sb", path: "/ip"},
	}
	if source == "" {
		return targets, nil
	}
	filtered := make([]egressIPTarget, 0, len(targets))
	for _, t := range targets {
		if strings.EqualFold(t.id, source) || strings.Contains(t.host, source) {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) == 0 {
		return nil, fmt.Errorf("unknown source %q", source)
	}
	return filtered, nil
}

func fetchIPViaSocks(socksHost string, socksPort int, source string, timeoutMs int, auth ...string) (string, error) {
	var username, password string
	if len(auth) > 0 {
		username = auth[0]
	}
	if len(auth) > 1 {
		password = auth[1]
	}
	targets, err := resolveEgressIPTargets(source)
	if err != nil {
		return "", err
	}

	var lastErr error
	for _, target := range targets {
		ip, err := fetchIPViaSocksTarget(socksHost, socksPort, timeoutMs, target.host, target.path, username, password)
		if err == nil && strings.TrimSpace(ip) != "" {
			return strings.TrimSpace(ip), nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("no egress ip endpoint available")
}

func fetchIPViaSocksTarget(socksHost string, socksPort int, timeoutMs int, domain string, reqPath string, username, password string) (string, error) {
	address := net.JoinHostPort(socksHost, strconv.Itoa(socksPort))
	conn, err := net.DialTimeout("tcp", address, time.Duration(timeoutMs)*time.Millisecond)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Duration(timeoutMs+1500) * time.Millisecond))

	if username != "" || password != "" {
		if _, err := conn.Write([]byte{0x05, 0x02, 0x00, 0x02}); err != nil {
			return "", err
		}
	} else {
		if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
			return "", err
		}
	}
	hello := make([]byte, 2)
	if _, err := io.ReadFull(conn, hello); err != nil {
		return "", err
	}
	if hello[0] != 0x05 || hello[1] == 0xff {
		return "", fmt.Errorf("socks handshake failed")
	}

	if hello[1] == 0x02 {
		uLen := len(username)
		pLen := len(password)
		if uLen > 255 || pLen > 255 {
			return "", fmt.Errorf("username or password exceeds 255 bytes")
		}
		authReq := make([]byte, 0, 3+uLen+pLen)
		authReq = append(authReq, 0x01, byte(uLen))
		authReq = append(authReq, []byte(username)...)
		authReq = append(authReq, byte(pLen))
		authReq = append(authReq, []byte(password)...)
		if _, err := conn.Write(authReq); err != nil {
			return "", err
		}
		authResp := make([]byte, 2)
		if _, err := io.ReadFull(conn, authResp); err != nil {
			return "", err
		}
		if authResp[1] != 0x00 {
			return "", fmt.Errorf("socks authentication failed")
		}
	}

	domainBytes := []byte(domain)
	request := make([]byte, 0, 7+len(domainBytes))
	request = append(request, 0x05, 0x01, 0x00, 0x03, byte(len(domainBytes)))
	request = append(request, domainBytes...)
	request = append(request, 0x00, 0x50)
	if _, err := conn.Write(request); err != nil {
		return "", err
	}

	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return "", err
	}
	if head[1] != 0x00 {
		return "", fmt.Errorf("socks connect failed: %d", int(head[1]))
	}
	switch head[3] {
	case 0x01:
		skip := make([]byte, 6)
		if _, err := io.ReadFull(conn, skip); err != nil {
			return "", err
		}
	case 0x03:
		length := make([]byte, 1)
		if _, err := io.ReadFull(conn, length); err != nil {
			return "", err
		}
		skip := make([]byte, int(length[0])+2)
		if _, err := io.ReadFull(conn, skip); err != nil {
			return "", err
		}
	case 0x04:
		skip := make([]byte, 18)
		if _, err := io.ReadFull(conn, skip); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("unknown atyp: %d", int(head[3]))
	}

	rawReq := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: sub2socks5-go/0.1.0\r\nConnection: close\r\n\r\n", reqPath, domain)
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		return "", err
	}
	responseBytes, err := io.ReadAll(io.LimitReader(conn, 64*1024))
	if err != nil {
		return "", err
	}
	text := string(responseBytes)
	if idx := strings.Index(text, "\r\n\r\n"); idx >= 0 {
		text = text[idx+4:]
	}
	ip := strings.TrimSpace(strings.Split(text, "\n")[0])
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("invalid egress ip response: %q", ip)
	}
	return ip, nil
}

func fetchIPViaHTTP(proxyHost string, proxyPort int, source string, timeoutMs int, auth ...string) (string, error) {
	var username, password string
	if len(auth) > 0 {
		username = auth[0]
	}
	if len(auth) > 1 {
		password = auth[1]
	}
	targets, err := resolveEgressIPTargets(source)
	if err != nil {
		return "", err
	}

	var lastErr error
	for _, target := range targets {
		ip, err := fetchIPViaHTTPTarget(proxyHost, proxyPort, timeoutMs, target.host, target.path, username, password)
		if err == nil && strings.TrimSpace(ip) != "" {
			return strings.TrimSpace(ip), nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("no egress ip endpoint available")
}

func fetchIPViaHTTPTarget(proxyHost string, proxyPort int, timeoutMs int, domain string, reqPath string, username, password string) (string, error) {
	address := net.JoinHostPort(proxyHost, strconv.Itoa(proxyPort))
	conn, err := net.DialTimeout("tcp", address, time.Duration(timeoutMs)*time.Millisecond)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Duration(timeoutMs+1500) * time.Millisecond))

	targetURL := fmt.Sprintf("http://%s%s", domain, reqPath)
	reqStr := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: sub2socks5-go/0.1.0\r\nConnection: close\r\n", targetURL, domain)
	if username != "" || password != "" {
		creds := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", username, password)))
		reqStr += fmt.Sprintf("Proxy-Authorization: Basic %s\r\n", creds)
	}
	reqStr += "\r\n"

	if _, err := conn.Write([]byte(reqStr)); err != nil {
		return "", err
	}

	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, 64*1024)), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusProxyAuthRequired {
		return "", fmt.Errorf("proxy authentication failed (HTTP 407)")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("proxy returned status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(strings.Split(string(bodyBytes), "\n")[0])
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("invalid egress ip response: %q", ip)
	}
	return ip, nil
}
