package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewHTTPServerHasConnectionTimeouts(t *testing.T) {
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	server := newHTTPServer("127.0.0.1:18080", handler)

	if server.Handler == nil {
		t.Fatal("server handler must be configured")
	}
	if server.ReadHeaderTimeout != 10*time.Second {
		t.Fatalf("unexpected ReadHeaderTimeout: %s", server.ReadHeaderTimeout)
	}
	if server.ReadTimeout != 30*time.Second {
		t.Fatalf("unexpected ReadTimeout: %s", server.ReadTimeout)
	}
	if server.WriteTimeout != 35*time.Minute {
		t.Fatalf("unexpected WriteTimeout: %s", server.WriteTimeout)
	}
	if server.IdleTimeout != 2*time.Minute {
		t.Fatalf("unexpected IdleTimeout: %s", server.IdleTimeout)
	}
	if server.MaxHeaderBytes != 64<<10 {
		t.Fatalf("unexpected MaxHeaderBytes: %d", server.MaxHeaderBytes)
	}
}

func TestAPIRequestBodyLimitReturnsPayloadTooLarge(t *testing.T) {
	app := newConcurrencyTestApp(t)
	handler := newHTTPHandler(app)
	body := append([]byte(`{"raw":"`), bytes.Repeat([]byte("x"), int(maxAPIRequestBodyBytes))...)
	body = append(body, []byte(`"}`)...)
	req := httptest.NewRequest(http.MethodPost, "/api/nodes/import", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected status %d, got %d: %s", http.StatusRequestEntityTooLarge, resp.Code, resp.Body.String())
	}
}

func TestHandleNextPortHonorsExclude(t *testing.T) {
	app := newConcurrencyTestApp(t)
	handler := newHTTPHandler(app)

	body := []byte(`{"host":"127.0.0.1","start":49152,"exclude":[49152,49153]}`)
	req := httptest.NewRequest(http.MethodPost, "/api/ports/next", bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.Code, resp.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	port := int(toFloat(out["port"]))
	if port == 49152 || port == 49153 || port < 49154 {
		t.Fatalf("expected excluded ports 49152/49153 to be skipped, got %d", port)
	}
}

func TestWriteJSONAtomicReplacesFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.json")
	if err := writeJSON(target, map[string]any{"v": 1}); err != nil {
		t.Fatalf("first writeJSON failed: %v", err)
	}
	if err := writeJSON(target, map[string]any{"v": 2}); err != nil {
		t.Fatalf("second writeJSON failed: %v", err)
	}
	var out map[string]any
	if err := readJSON(target, &out); err != nil {
		t.Fatalf("readJSON failed: %v", err)
	}
	if int(toFloat(out["v"])) != 2 {
		t.Fatalf("expected v=2, got %#v", out)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected no leftover temp files, got %d entries", len(entries))
	}
}

func TestResolvePlatformFromSuffix(t *testing.T) {
	plat, err := resolvePlatformFromSuffix("linux-arm64")
	if err != nil {
		t.Fatalf("expected valid suffix to succeed, got %v", err)
	}
	if mustStr(plat["os"]) != "linux" || mustStr(plat["archName"]) != "arm64" || mustStr(plat["executableName"]) != "sing-box" {
		t.Fatalf("unexpected platform: %#v", plat)
	}
	win, err := resolvePlatformFromSuffix("windows-amd64")
	if err != nil {
		t.Fatalf("expected windows-amd64 to succeed, got %v", err)
	}
	if mustStr(win["executableName"]) != "sing-box.exe" {
		t.Fatalf("expected sing-box.exe, got %q", mustStr(win["executableName"]))
	}
	if _, err := resolvePlatformFromSuffix("unknown-arch"); err == nil {
		t.Fatal("expected invalid suffix to return error")
	}
}

func TestHandleKernelArchRejectsInvalidSuffix(t *testing.T) {
	app := newConcurrencyTestApp(t)
	handler := newHTTPHandler(app)

	req := httptest.NewRequest(http.MethodPost, "/api/kernel/architecture", bytes.NewReader([]byte(`{"assetSuffix":"plan9-mips"}`)))
	req.Header.Set("content-type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported suffix, got %d: %s", resp.Code, resp.Body.String())
	}
}

func TestHandleKernelArchPersistsSelectedSuffix(t *testing.T) {
	app := newConcurrencyTestApp(t)
	handler := newHTTPHandler(app)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/kernel/architecture", bytes.NewReader([]byte(`{"assetSuffix":"darwin-arm64"}`))).WithContext(ctx)
	req.Header.Set("content-type", "application/json")
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.Code, resp.Body.String())
	}
	active := app.activePlatform()
	if mustStr(active["assetSuffix"]) != "darwin-arm64" {
		t.Fatalf("expected persisted activePlatform darwin-arm64, got %#v", active)
	}
}
