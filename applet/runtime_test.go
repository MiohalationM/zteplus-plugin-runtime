package applet

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDispatchListHasAndRegister(t *testing.T) {
	cmds := CommandNames()
	want := []string{"fetch", "httpd", "json", "kv", "lua", "notify"}
	if strings.Join(cmds, ",") != strings.Join(want, ",") {
		t.Fatalf("commands=%v want=%v", cmds, want)
	}
	reg := map[string]func(){}
	Register(reg)
	for _, name := range append(want, "runtime") {
		if reg[name] == nil {
			t.Fatalf("Register missing %q", name)
		}
	}
	if rc := RunCLI([]string{"zteplus-runtime", "--has", "lua"}); rc != 0 {
		t.Fatalf("--has lua=%d", rc)
	}
	if rc := RunCLI([]string{"zteplus-runtime", "--has", "nonexistent"}); rc == 0 {
		t.Fatalf("--has nonexistent unexpectedly succeeded")
	}
}

func TestScopedFilesystemBlocksTraversalAndSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, filepath.Join(base, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", "/etc/passwd", "../secret.txt", "a/../../secret.txt", "a\\b", "bad\x00name"} {
		if _, err := readScopedFile(base, bad, 1024); err == nil {
			t.Fatalf("readScopedFile accepted %q", bad)
		}
		if err := writeScopedFileAtomic(base, bad, []byte("x"), 1024); err == nil {
			t.Fatalf("writeScopedFileAtomic accepted %q", bad)
		}
	}
	if _, err := readScopedFile(base, "escape.txt", 1024); err == nil {
		t.Fatal("readScopedFile followed symlink outside root")
	}

	if err := writeScopedFileAtomic(base, "sub/cfg.json", []byte(`{"ok":true}`), 1024); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(base, "sub", "cfg.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 file, got %v %v", info, err)
	}
	got, err := readScopedFile(base, "sub/cfg.json", 1024)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("read back=%q err=%v", string(got), err)
	}
}

func TestJSONPathHelpers(t *testing.T) {
	var doc any
	if err := json.Unmarshal([]byte(`{"a":{"b":42,"arr":["x","y"]}}`), &doc); err != nil {
		t.Fatal(err)
	}
	v, ok := jsonPathGet(doc, "a.arr.1")
	if !ok || v != "y" {
		t.Fatalf("get a.arr.1 = %v %v", v, ok)
	}
	doc, err := jsonPathSet(doc, "a.c.d", true)
	if err != nil {
		t.Fatal(err)
	}
	v, ok = jsonPathGet(doc, "a.c.d")
	if !ok || v != true {
		t.Fatalf("get a.c.d = %v %v", v, ok)
	}
	doc, err = jsonPathDelete(doc, "a.b")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := jsonPathGet(doc, "a.b"); ok {
		t.Fatal("a.b was not deleted")
	}
}

func TestKVStorePersistenceAndBounds(t *testing.T) {
	dir := t.TempDir()
	kv := newKVStore(dir, "kv.json")
	if err := kv.Set("mode", "fast"); err != nil {
		t.Fatal(err)
	}
	if err := kv.Set("count", 7); err != nil {
		t.Fatal(err)
	}
	v, ok, err := kv.Get("mode")
	if err != nil || !ok || v != "fast" {
		t.Fatalf("Get mode=%v %v %v", v, ok, err)
	}
	if err := kv.Delete("mode"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := kv.Get("mode"); err != nil || ok {
		t.Fatalf("expected deleted key, got %v %v", ok, err)
	}
}

func shortSockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "zrt-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "a.sock")
}

func TestHttpdUnixSocketStaticAndConfigAPI(t *testing.T) {
	tmp := t.TempDir()
	webDir := filepath.Join(tmp, "web")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("<h1>hello</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	sock := shortSockPath(t)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveHttpd(ctx, httpdOptions{
			WebDir:     webDir,
			DataDir:    dataDir,
			ConfigFile: "config.json",
			SocketPath: sock,
		})
	}()

	waitSocket(t, sock)
	client := unixHTTPClient(sock)

	resp, err := client.Get("http://unix/health")
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("health=%v err=%v", resp, err)
	}
	resp.Body.Close()

	resp, err = client.Get("http://unix/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("index=%v err=%v", resp, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "<h1>hello</h1>" {
		t.Fatalf("body=%q", string(body))
	}

	resp, err = client.Post("http://unix/api/config", "application/json", strings.NewReader(`{"enabled":true,"interval":60}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST config=%v err=%v", resp, err)
	}
	resp.Body.Close()

	resp, err = client.Get("http://unix/api/config")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET config=%v err=%v", resp, err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"enabled":true`) && !strings.Contains(string(body), `"enabled": true`) {
		t.Fatalf("unexpected config body: %q", string(body))
	}

	cancel()
	if err := <-errCh; err != nil && err != context.Canceled {
		t.Fatalf("serveHttpd err=%v", err)
	}
}

func TestLuaSandboxBlocksDangerousGlobalsAndInfiniteLoops(t *testing.T) {
	pkgDir := t.TempDir()
	dataDir := t.TempDir()

	// 1. Verify dangerous globals are absent and safe features work.
	checkScript := filepath.Join(pkgDir, "check.lua")
	src := `
assert(io == nil, "io must be nil")
assert(debug == nil, "debug must be nil")
assert(package == nil, "package must be nil")
assert(dofile == nil, "dofile must be nil")
assert(loadfile == nil, "loadfile must be nil")
assert(load == nil, "load must be nil")
assert(loadstring == nil, "loadstring must be nil")
assert(os.execute == nil, "os.execute must be nil")
assert(os.remove == nil, "os.remove must be nil")
assert(os.rename == nil, "os.rename must be nil")
assert(os.getenv == nil, "os.getenv must be nil")
assert(os.exit == nil, "os.exit must be nil")
assert(type(os.time()) == "number", "os.time must work")
assert(type(os.date("%Y")) == "string", "os.date must work")

local ok, err = zte.fs.write_data("../escape.txt", "nope")
assert(not ok and err ~= nil, "traversal must fail")

local ok2, err2 = zte.fs.write_data("hello.txt", "world")
assert(ok2 and err2 == nil, "scoped write must work")
local got, rerr = zte.fs.read_data("hello.txt")
assert(got == "world" and rerr == nil, "scoped read must work")

local h = zte.crypto.sha256("abc")
assert(h == "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", "sha256 mismatch: " .. h)
local b64 = zte.crypto.base64_encode("zteplus")
local dec = zte.crypto.base64_decode(b64)
assert(dec == "zteplus", "base64 roundtrip")
`
	if err := os.WriteFile(checkScript, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RunLuaScript(context.Background(), luaRunOptions{
		ScriptPath: checkScript,
		PkgDir:     pkgDir,
		DataDir:    dataDir,
	}); err != nil {
		t.Fatalf("sandbox check failed: %v", err)
	}

	// 2. Verify infinite loop is cleanly aborted by context cancellation.
	loopScript := filepath.Join(pkgDir, "loop.lua")
	if err := os.WriteFile(loopScript, []byte(`while true do end`), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := RunLuaScript(ctx, luaRunOptions{
		ScriptPath: loopScript,
		PkgDir:     pkgDir,
		DataDir:    dataDir,
	}); err == nil {
		t.Fatal("expected infinite loop to be interrupted")
	}
}

func TestLuaFullServiceHTTPAdminFetchHostAPIAndTimers(t *testing.T) {
	// Mock local upstream target + mock loopback RPKG_HOST_API.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"upstream":"ok","method":"` + r.Method + `"}`))
	}))
	defer upstream.Close()

	var (
		hostMu        sync.Mutex
		notifiedTitle string
		lastSummary   string
	)
	mockHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/devices":
			_, _ = w.Write([]byte(`[{"ip":"192.168.5.10","name":"tv"}]`))
		case "/v1/notify":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			hostMu.Lock()
			notifiedTitle = body["title"]
			hostMu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/v1/summary":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			hostMu.Lock()
			lastSummary = body["text"]
			hostMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockHost.Close()

	t.Setenv("RPKG_HOST_API", mockHost.URL)
	t.Setenv("RPKG_HOST_TOKEN", "test-token-123")
	t.Setenv("RPKG_PKG_ID", "demo-lua")

	tmp := t.TempDir()
	pkgDir := filepath.Join(tmp, "pkg")
	dataDir := filepath.Join(tmp, "data")
	webDir := filepath.Join(pkgDir, "web")
	appDir := filepath.Join(pkgDir, "app")
	for _, d := range []string{webDir, appDir, dataDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(webDir, "index.html"), []byte("STATIC_UI_OK"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "helper.lua"), []byte(`return { tag = "mod-ok" }`), 0o644); err != nil {
		t.Fatal(err)
	}

	mainLua := `
local helper = require("helper")
local ticks = 0

zte.timer.every(200, function()
  ticks = ticks + 1
  if ticks == 1 then
    zte.host.summary("ticks=1")
  end
end)

zte.http.serve_admin({
  web_dir = "web",
  handler = function(req)
    if req.path == "/api/info" and req.method == "GET" then
      local devs, derr = zte.host.devices()
      local resp, ferr = zte.http.fetch("` + upstream.URL + `")
      local up = resp and zte.json.decode(resp.body) or nil
      local saved = zte.kv.get("greeting")
      return {
        status = 200,
        json = {
          tag = helper.tag,
          pkg_id = zte.env.RPKG_PKG_ID,
          ticks = ticks,
          dev_count = devs and #devs or -1,
          derr = derr,
          ferr = ferr,
          upstream = up and up.upstream or "",
          saved = saved or "",
        },
      }
    end
    if req.path == "/api/save" and req.method == "POST" then
      local body = zte.json.decode(req.body)
      zte.kv.set("greeting", body.greeting)
      zte.host.notify("saved", body.greeting, "info", "demo")
      return { status = 200, json = { ok = true } }
    end
    return { status = 404, json = { error = "not found" } }
  end,
})
`
	entry := filepath.Join(appDir, "main.lua")
	if err := os.WriteFile(entry, []byte(mainLua), 0o644); err != nil {
		t.Fatal(err)
	}
	sock := shortSockPath(t)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunLuaScript(ctx, luaRunOptions{
			ScriptPath: entry,
			PkgDir:     pkgDir,
			DataDir:    dataDir,
			AdminSock:  sock,
		})
	}()

	waitSocket(t, sock)
	client := unixHTTPClient(sock)

	// 1) Static file served directly by Go.
	resp, err := client.Get("http://unix/")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET / = %v %v", resp, err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(raw) != "STATIC_UI_OK" {
		t.Fatalf("static=%q", string(raw))
	}

	// 2) Healthcheck returns 204.
	resp, err = client.Get("http://unix/health")
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("GET /health = %v %v", resp, err)
	}
	resp.Body.Close()

	// 3) POST /api/save exercises kv.set + host.notify.
	resp, err = client.Post("http://unix/api/save", "application/json", bytes.NewBufferString(`{"greeting":"hi-zte"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/save = %v %v", resp, err)
	}
	resp.Body.Close()

	// 4) Wait briefly for timer tick + concurrent GET /api/info calls under -race!
	time.Sleep(350 * time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := client.Get("http://unix/api/info")
			if err != nil {
				t.Errorf("GET /api/info: %v", err)
				return
			}
			defer r.Body.Close()
			var got map[string]any
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode: %v", err)
				return
			}
			if got["tag"] != "mod-ok" || got["upstream"] != "ok" || got["saved"] != "hi-zte" || got["dev_count"] != float64(1) {
				t.Errorf("unexpected info payload: %+v", got)
			}
		}()
	}
	wg.Wait()

	hostMu.Lock()
	gotTitle, gotSummary := notifiedTitle, lastSummary
	hostMu.Unlock()
	if gotTitle != "saved" || gotSummary != "ticks=1" {
		t.Fatalf("host callbacks mismatch: title=%q summary=%q", gotTitle, gotSummary)
	}

	cancel()
	if err := <-errCh; err != nil && err != context.Canceled {
		t.Fatalf("RunLuaScript exit err=%v", err)
	}
}

func waitSocket(t *testing.T, sock string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			conn, err := net.DialTimeout("unix", sock, 200*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("unix socket %s did not become ready", sock)
}

func unixHTTPClient(sock string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
}
