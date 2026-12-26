package applet

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"
)

const (
	defaultLuaMaxReqBody = 512 << 10
	maxLuaMaxReqBody     = 2 << 20
)

func (e *luaEngine) newLuaHTTPModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	mod.RawSetString("fetch", L.NewFunction(e.luaHTTPFetch))
	mod.RawSetString("serve_admin", L.NewFunction(e.luaServeAdmin))
	mod.RawSetString("serve_lan", L.NewFunction(e.luaServeLAN))
	return mod
}

func (e *luaEngine) luaHTTPFetch(L *lua.LState) int {
	req := fetchRequest{
		Method:          http.MethodGet,
		Timeout:         defaultFetchTimeout,
		MaxBytes:        defaultFetchMaxBytes,
		FollowRedirects: true,
	}
	first := L.CheckAny(1)
	switch v := first.(type) {
	case lua.LString:
		req.URL = string(v)
	case *lua.LTable:
		req.URL = luaTableString(v, "url")
		if m := luaTableString(v, "method"); m != "" {
			req.Method = m
		}
		if b := v.RawGetString("body"); b != lua.LNil {
			if tbl, ok := b.(*lua.LTable); ok {
				goVal, err := luaToGo(tbl, 0)
				if err != nil {
					L.Push(lua.LNil)
					L.Push(lua.LString(err.Error()))
					return 2
				}
				raw, err := json.Marshal(goVal)
				if err != nil {
					L.Push(lua.LNil)
					L.Push(lua.LString(err.Error()))
					return 2
				}
				req.Body = raw
				if req.Headers == nil {
					req.Headers = map[string]string{}
				}
				req.Headers["Content-Type"] = "application/json"
			} else {
				req.Body = []byte(b.String())
			}
		}
		if ht, ok := v.RawGetString("headers").(*lua.LTable); ok {
			if req.Headers == nil {
				req.Headers = map[string]string{}
			}
			ht.ForEach(func(k, val lua.LValue) {
				req.Headers[k.String()] = val.String()
			})
		}
		if ms, ok := v.RawGetString("timeout_ms").(lua.LNumber); ok && ms > 0 {
			req.Timeout = time.Duration(ms) * time.Millisecond
		}
		if mb, ok := v.RawGetString("max_bytes").(lua.LNumber); ok && mb > 0 {
			req.MaxBytes = int64(mb)
		}
		if fr, ok := v.RawGetString("follow_redirects").(lua.LBool); ok {
			req.FollowRedirects = bool(fr)
		}
	default:
		L.ArgError(1, "expected URL string or options table")
		return 0
	}

	callCtx := L.Context()
	if callCtx == nil {
		callCtx = e.ctx
	}
	resp, err := doFetch(callCtx, req)
	if err != nil {
		L.Push(lua.LNil)
		L.Push(lua.LString(err.Error()))
		return 2
	}
	out := L.NewTable()
	out.RawSetString("status", lua.LNumber(resp.Status))
	out.RawSetString("body", lua.LString(string(resp.Body)))
	out.RawSetString("headers", goToLua(L, resp.Headers))
	L.Push(out)
	return 1
}

func (e *luaEngine) parseServerSpec(L *lua.LState, argIdx int, kind string, port int) *luaServerSpec {
	spec := &luaServerSpec{
		kind:         kind,
		port:         port,
		maxBodyBytes: defaultLuaMaxReqBody,
	}
	v := L.CheckAny(argIdx)
	switch x := v.(type) {
	case *lua.LFunction:
		spec.handler = x
	case *lua.LTable:
		spec.webDir = luaTableString(x, "web_dir")
		if fn, ok := x.RawGetString("handler").(*lua.LFunction); ok {
			spec.handler = fn
		}
		if ch, ok := x.RawGetString("custom_health").(lua.LBool); ok {
			spec.customHealth = bool(ch)
		}
		if mb, ok := x.RawGetString("max_body_bytes").(lua.LNumber); ok && mb > 0 {
			spec.maxBodyBytes = min(int64(mb), maxLuaMaxReqBody)
		}
	default:
		L.ArgError(argIdx, "expected handler function or options table")
		return nil
	}
	return spec
}

func (e *luaEngine) luaServeAdmin(L *lua.LState) int {
	if e.started.Load() {
		L.RaiseError("serve_admin 必须在脚本顶层初始化阶段调用")
		return 0
	}
	for _, s := range e.servers {
		if s.kind == "admin" {
			L.RaiseError("serve_admin 不能重复注册")
			return 0
		}
	}
	spec := e.parseServerSpec(L, 1, "admin", 0)
	if spec != nil {
		if spec.webDir == "" {
			if st, err := os.Stat(filepath.Join(e.pkgDirAbs, "web")); err == nil && st.IsDir() {
				spec.webDir = "web"
			}
		}
		e.servers = append(e.servers, spec)
	}
	return 0
}

func (e *luaEngine) luaServeLAN(L *lua.LState) int {
	if e.started.Load() {
		L.RaiseError("serve_lan 必须在脚本顶层初始化阶段调用")
		return 0
	}
	port := L.CheckInt(1)
	if port < 1024 || port > 65535 {
		L.ArgError(1, "LAN 端口范围必须为 1024–65535")
		return 0
	}
	spec := e.parseServerSpec(L, 2, "lan", port)
	if spec != nil {
		e.servers = append(e.servers, spec)
	}
	return 0
}

func (e *luaEngine) startServers() error {
	for _, spec := range e.servers {
		if err := e.startOneServer(spec); err != nil {
			return err
		}
	}
	return nil
}

func (e *luaEngine) startOneServer(spec *luaServerSpec) error {
	var (
		ln        net.Listener
		desc      string
		lanSub    netip.Prefix
		checkSub  bool
		extraStop func()
		err       error
	)
	if spec.kind == "admin" {
		ln, desc, err = listenAdminEndpoint(e.opts.AdminSock, e.opts.AdminPort)
		if err != nil {
			return fmt.Errorf("serve_admin 启动失败: %w", err)
		}
		if e.opts.AdminSock != "" {
			sock := e.opts.AdminSock
			extraStop = func() { _ = os.Remove(sock) }
		}
	} else {
		ip, perr := netip.ParseAddr(strings.TrimSpace(e.opts.LANIP))
		if perr != nil {
			return errors.New("serve_lan 需要有效的 RPKG_LAN_IP")
		}
		lanSub, err = lanPrefix(ip)
		if err != nil {
			return fmt.Errorf("serve_lan: %w", err)
		}
		addr := net.JoinHostPort(ip.String(), strconv.Itoa(spec.port))
		ln, err = net.Listen("tcp4", addr)
		if err != nil {
			return fmt.Errorf("serve_lan 无法监听 %s: %w", addr, err)
		}
		desc = "http://" + ln.Addr().String()
		checkSub = true
	}

	var (
		staticRoot *os.Root
		staticSrv  http.Handler
	)
	if spec.webDir != "" {
		cleanWeb, cerr := cleanRelPath(spec.webDir)
		if cerr != nil {
			_ = ln.Close()
			if extraStop != nil {
				extraStop()
			}
			return fmt.Errorf("无效的 web_dir %q: %w", spec.webDir, cerr)
		}
		pkgRoot, rerr := os.OpenRoot(e.pkgDirAbs)
		if rerr != nil {
			_ = ln.Close()
			if extraStop != nil {
				extraStop()
			}
			return rerr
		}
		subRoot, serr := pkgRoot.OpenRoot(cleanWeb)
		_ = pkgRoot.Close()
		if serr != nil {
			_ = ln.Close()
			if extraStop != nil {
				extraStop()
			}
			return fmt.Errorf("无法打开静态目录 %q: %w", cleanWeb, serr)
		}
		staticRoot = subRoot
		staticSrv = http.FileServer(http.FS(staticRoot.FS()))
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if checkSub {
			clientAP, perr := netip.ParseAddrPort(r.RemoteAddr)
			if perr != nil || !lanSub.Contains(clientAP.Addr().Unmap()) {
				http.Error(w, "仅限局域网同网段访问", http.StatusForbidden)
				return
			}
		}
		if spec.kind == "admin" && !spec.customHealth && r.Method == http.MethodGet && r.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if staticRoot != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if tryServeStatic(staticRoot, staticSrv, w, r) {
				return
			}
		}
		if spec.handler == nil {
			http.NotFound(w, r)
			return
		}
		e.dispatchLuaHTTP(spec, w, r)
	})

	srv := &http.Server{
		Handler:        handler,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   20 * time.Second,
		IdleTimeout:    30 * time.Second,
		MaxHeaderBytes: 32 << 10,
	}

	e.httpSrvsMu.Lock()
	e.httpSrvs = append(e.httpSrvs, srv)
	e.closers = append(e.closers, func() {
		_ = ln.Close()
		if staticRoot != nil {
			_ = staticRoot.Close()
		}
		if extraStop != nil {
			extraStop()
		}
	})
	e.httpSrvsMu.Unlock()

	e.runningWG.Add(1)
	go func() {
		defer e.runningWG.Done()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[lua] %s server stopped: %v", spec.kind, err)
			e.cancel()
		}
	}()
	log.Printf("[lua] %s listening on %s", spec.kind, desc)
	return nil
}

func tryServeStatic(root *os.Root, srv http.Handler, w http.ResponseWriter, r *http.Request) bool {
	p := r.URL.Path
	if p == "/" || p == "" {
		if st, err := root.Stat("index.html"); err == nil && st.Mode().IsRegular() {
			srv.ServeHTTP(w, r)
			return true
		}
		return false
	}
	rel := strings.TrimPrefix(p, "/")
	clean, err := cleanRelPath(rel)
	if err != nil {
		return false
	}
	if st, err := root.Stat(clean); err == nil && st.Mode().IsRegular() {
		srv.ServeHTTP(w, r)
		return true
	}
	return false
}

type luaHTTPResp struct {
	status  int
	headers map[string]string
	body    []byte
	errMsg  string
}

func (e *luaEngine) dispatchLuaHTTP(spec *luaServerSpec, w http.ResponseWriter, r *http.Request) {
	maxBody := spec.maxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultLuaMaxReqBody
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": "读取请求体失败"})
		return
	}
	if int64(len(bodyBytes)) > maxBody {
		writeJSONResp(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "请求体超过大小限制"})
		return
	}

	reqHeaders := make(map[string]string, len(r.Header))
	for k, vals := range r.Header {
		if len(vals) > 0 {
			lk := strings.ToLower(k)
			if lk == "authorization" || lk == "cookie" {
				continue
			}
			reqHeaders[lk] = strings.Join(vals, ", ")
		}
	}
	reqQuery := make(map[string]string, len(r.URL.Query()))
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			reqQuery[k] = vals[0]
		}
	}

	var out luaHTTPResp
	err = e.submitJob(r.Context(), luaHTTPTimeout, func(L *lua.LState) {
		reqTbl := L.NewTable()
		reqTbl.RawSetString("method", lua.LString(r.Method))
		reqTbl.RawSetString("path", lua.LString(r.URL.Path))
		reqTbl.RawSetString("raw_query", lua.LString(r.URL.RawQuery))
		reqTbl.RawSetString("remote_addr", lua.LString(r.RemoteAddr))
		reqTbl.RawSetString("body", lua.LString(string(bodyBytes)))
		reqTbl.RawSetString("headers", goToLua(L, reqHeaders))
		reqTbl.RawSetString("query", goToLua(L, reqQuery))

		if err := L.CallByParam(lua.P{
			Fn:      spec.handler,
			NRet:    1,
			Protect: true,
		}, reqTbl); err != nil {
			out.errMsg = err.Error()
			return
		}
		ret := L.Get(-1)
		L.Pop(1)
		out = decodeLuaHTTPResp(ret)
	})
	if err != nil {
		writeJSONResp(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	if out.errMsg != "" {
		log.Printf("[lua] handler error (%s %s): %s", r.Method, r.URL.Path, out.errMsg)
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"error": "插件脚本处理异常"})
		return
	}
	for k, v := range out.headers {
		if k != "" {
			w.Header().Set(k, v)
		}
	}
	if out.status < 100 || out.status > 599 {
		out.status = http.StatusOK
	}
	w.WriteHeader(out.status)
	if len(out.body) > 0 {
		_, _ = w.Write(out.body)
	}
}

func decodeLuaHTTPResp(ret lua.LValue) luaHTTPResp {
	res := luaHTTPResp{
		status:  http.StatusOK,
		headers: map[string]string{},
	}
	switch v := ret.(type) {
	case *lua.LNilType:
		res.status = http.StatusNoContent
	case lua.LString:
		res.headers["Content-Type"] = "text/plain; charset=utf-8"
		res.body = []byte(string(v))
	case *lua.LTable:
		if st, ok := v.RawGetString("status").(lua.LNumber); ok && st >= 100 && st <= 599 {
			res.status = int(st)
		}
		if ht, ok := v.RawGetString("headers").(*lua.LTable); ok {
			ht.ForEach(func(k, val lua.LValue) {
				res.headers[k.String()] = val.String()
			})
		}
		if jv := v.RawGetString("json"); jv != lua.LNil {
			goVal, err := luaToGo(jv, 0)
			if err != nil {
				res.errMsg = err.Error()
				return res
			}
			raw, err := json.Marshal(goVal)
			if err != nil {
				res.errMsg = err.Error()
				return res
			}
			if _, ok := res.headers["Content-Type"]; !ok {
				res.headers["Content-Type"] = "application/json; charset=utf-8"
			}
			res.body = raw
			return res
		}
		if bv := v.RawGetString("body"); bv != lua.LNil {
			res.body = []byte(bv.String())
			if _, ok := res.headers["Content-Type"]; !ok {
				res.headers["Content-Type"] = "text/plain; charset=utf-8"
			}
		}
	default:
		res.headers["Content-Type"] = "text/plain; charset=utf-8"
		res.body = []byte(v.String())
	}
	return res
}

func luaTableString(t *lua.LTable, key string) string {
	if s, ok := t.RawGetString(key).(lua.LString); ok {
		return string(s)
	}
	return ""
}
