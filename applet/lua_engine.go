package applet

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	lua "github.com/yuin/gopher-lua"
)

const (
	luaInitTimeout    = 30 * time.Second
	luaHTTPTimeout    = 15 * time.Second
	luaTimerTimeout   = 30 * time.Second
	luaMaxTimers      = 16
	luaMinTimerMs     = 200
	luaMaxScriptBytes = 1 << 20 // 1 MiB max script source
	luaMaxJobQueue    = 64
)

type luaRunOptions struct {
	ScriptPath string
	PkgDir     string
	DataDir    string
	AdminSock  string
	AdminPort  string
	LANIP      string
	ScriptArgs []string
}

func runLuaCLI(args []string) int {
	applyEmbeddedDefaults()
	fsFlags := flag.NewFlagSet("lua", flag.ContinueOnError)
	fsFlags.SetOutput(os.Stderr)
	var (
		pkgDir    string
		dataDir   string
		adminSock string
		adminPort string
		lanIP     string
	)
	fsFlags.StringVar(&pkgDir, "pkg", "", "Override RPKG_PKG_DIR")
	fsFlags.StringVar(&dataDir, "data", "", "Override RPKG_DATA_DIR")
	fsFlags.StringVar(&adminSock, "socket", "", "Override RPKG_ADMIN_SOCKET")
	fsFlags.StringVar(&adminPort, "port", "", "Override RPKG_ADMIN_PORT")
	fsFlags.StringVar(&lanIP, "lan-ip", "", "Override RPKG_LAN_IP")
	if err := fsFlags.Parse(args); err != nil {
		return 2
	}
	if fsFlags.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: lua [flags] <entry.lua> [script-args...]")
		return 2
	}
	scriptPath := fsFlags.Arg(0)
	if pkgDir == "" {
		pkgDir = strings.TrimSpace(os.Getenv("RPKG_PKG_DIR"))
		if pkgDir == "" {
			pkgDir = filepath.Dir(scriptPath)
		}
	}
	if dataDir == "" {
		dataDir = strings.TrimSpace(os.Getenv("RPKG_DATA_DIR"))
	}
	if adminSock == "" {
		adminSock = strings.TrimSpace(os.Getenv("RPKG_ADMIN_SOCKET"))
	}
	if adminPort == "" {
		adminPort = strings.TrimSpace(os.Getenv("RPKG_ADMIN_PORT"))
	}
	if lanIP == "" {
		lanIP = strings.TrimSpace(os.Getenv("RPKG_LAN_IP"))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := RunLuaScript(ctx, luaRunOptions{
		ScriptPath: scriptPath,
		PkgDir:     pkgDir,
		DataDir:    dataDir,
		AdminSock:  adminSock,
		AdminPort:  adminPort,
		LANIP:      lanIP,
		ScriptArgs: fsFlags.Args()[1:],
	}); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "lua: %v\n", err)
		return 1
	}
	return 0
}

type vmJob struct {
	ctx     context.Context
	timeout time.Duration
	fn      func(L *lua.LState)
	done    chan struct{}
}

type luaTimerSpec struct {
	id       int64
	every    bool
	interval time.Duration
	fn       *lua.LFunction
	stopCh   chan struct{}
	stopOnce sync.Once
}

func (t *luaTimerSpec) stop() {
	t.stopOnce.Do(func() { close(t.stopCh) })
}

type luaServerSpec struct {
	kind         string // "admin" | "lan"
	port         int
	webDir       string
	customHealth bool
	maxBodyBytes int64
	handler      *lua.LFunction
}

type luaEngine struct {
	ctx       context.Context
	cancel    context.CancelFunc
	opts      luaRunOptions
	pkgDirAbs string
	dataDir   string
	kv        *kvStore
	host      *hostClient

	L      *lua.LState
	jobs   chan vmJob
	doneCh chan struct{}

	loadedMods  map[string]lua.LValue
	loadingMods map[string]bool

	servers    []*luaServerSpec
	timersMu   sync.Mutex
	timers     map[int64]*luaTimerSpec
	nextTimer  atomic.Int64
	started    atomic.Bool
	runningWG  sync.WaitGroup
	httpSrvsMu sync.Mutex
	httpSrvs   []*http.Server
	closers    []func()
}

// RunLuaScript executes a sandboxed Lua 5.1 plugin entry script. If the script
// registers HTTP servers or timers, RunLuaScript serves them until ctx cancels.
func RunLuaScript(parent context.Context, opts luaRunOptions) error {
	pkgDir := strings.TrimSpace(opts.PkgDir)
	if pkgDir == "" {
		pkgDir = filepath.Dir(opts.ScriptPath)
	}
	pkgAbs, err := filepath.Abs(pkgDir)
	if err != nil {
		return err
	}
	scriptAbs, err := filepath.Abs(opts.ScriptPath)
	if err != nil {
		return err
	}
	relScript, err := filepath.Rel(pkgAbs, scriptAbs)
	if err != nil {
		return errors.New("入口脚本必须位于插件目录内")
	}
	relScript = filepath.ToSlash(relScript)
	scriptBytes, err := readScopedFile(pkgAbs, relScript, luaMaxScriptBytes)
	if err != nil {
		return fmt.Errorf("读取入口脚本失败: %w", err)
	}

	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir != "" {
		dataDir, err = filepath.Abs(dataDir)
		if err != nil {
			return err
		}
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	eng := &luaEngine{
		ctx:         ctx,
		cancel:      cancel,
		opts:        opts,
		pkgDirAbs:   pkgAbs,
		dataDir:     dataDir,
		kv:          newKVStore(dataDir, "kv.json"),
		host:        newHostClientFromEnv(),
		jobs:        make(chan vmJob, luaMaxJobQueue),
		doneCh:      make(chan struct{}),
		loadedMods:  map[string]lua.LValue{},
		loadingMods: map[string]bool{},
		timers:      map[int64]*luaTimerSpec{},
	}

	L := lua.NewState(lua.Options{
		SkipOpenLibs:    true,
		CallStackSize:   128,
		RegistrySize:    4096,
		RegistryMaxSize: 32768,
	})
	eng.L = L
	defer func() {
		eng.shutdownAll()
		close(eng.doneCh)
		L.Close()
	}()

	eng.installSandbox(L)

	initCtx, initCancel := context.WithTimeout(ctx, luaInitTimeout)
	L.SetContext(initCtx)
	err = L.DoString(string(scriptBytes))
	initCancel()
	L.SetContext(ctx)
	if err != nil {
		return fmt.Errorf("脚本初始化失败: %w", err)
	}

	if len(eng.servers) == 0 && eng.timerCount() == 0 {
		return nil
	}

	if err := eng.startServers(); err != nil {
		return err
	}
	eng.started.Store(true)
	eng.startRegisteredTimers()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case job := <-eng.jobs:
			eng.execJob(job)
		}
	}
}

func (e *luaEngine) execJob(job vmJob) {
	defer close(job.done)
	baseCtx := job.ctx
	if baseCtx == nil {
		baseCtx = e.ctx
	}
	timeout := job.timeout
	if timeout <= 0 {
		timeout = luaHTTPTimeout
	}
	callCtx, cancel := context.WithTimeout(baseCtx, timeout)
	// Also stop if parent engine shuts down.
	stopWatch := context.AfterFunc(e.ctx, cancel)
	e.L.SetContext(callCtx)
	job.fn(e.L)
	stopWatch()
	cancel()
	e.L.SetContext(e.ctx)
}

func (e *luaEngine) submitJob(ctx context.Context, timeout time.Duration, fn func(L *lua.LState)) error {
	job := vmJob{
		ctx:     ctx,
		timeout: timeout,
		fn:      fn,
		done:    make(chan struct{}),
	}
	select {
	case <-e.ctx.Done():
		return e.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case e.jobs <- job:
	default:
		return errors.New("脚本事件队列已满")
	}
	select {
	case <-job.done:
		return nil
	case <-e.ctx.Done():
		return e.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *luaEngine) timerCount() int {
	e.timersMu.Lock()
	defer e.timersMu.Unlock()
	return len(e.timers)
}

func (e *luaEngine) startRegisteredTimers() {
	e.timersMu.Lock()
	list := make([]*luaTimerSpec, 0, len(e.timers))
	for _, t := range e.timers {
		list = append(list, t)
	}
	e.timersMu.Unlock()
	for _, t := range list {
		e.launchTimer(t)
	}
}

func (e *luaEngine) launchTimer(t *luaTimerSpec) {
	e.runningWG.Add(1)
	go func() {
		defer e.runningWG.Done()
		if !t.every {
			tm := time.NewTimer(t.interval)
			defer tm.Stop()
			select {
			case <-e.ctx.Done():
				return
			case <-t.stopCh:
				return
			case <-tm.C:
			}
			e.timersMu.Lock()
			delete(e.timers, t.id)
			e.timersMu.Unlock()
			_ = e.submitJob(e.ctx, luaTimerTimeout, func(L *lua.LState) {
				if err := L.CallByParam(lua.P{Fn: t.fn, NRet: 0, Protect: true}); err != nil {
					log.Printf("[lua] timer.after error: %v", err)
				}
			})
			return
		}
		tk := time.NewTicker(t.interval)
		defer tk.Stop()
		for {
			select {
			case <-e.ctx.Done():
				return
			case <-t.stopCh:
				return
			case <-tk.C:
				_ = e.submitJob(e.ctx, luaTimerTimeout, func(L *lua.LState) {
					if err := L.CallByParam(lua.P{Fn: t.fn, NRet: 0, Protect: true}); err != nil {
						log.Printf("[lua] timer.every error: %v", err)
					}
				})
			}
		}
	}()
}

func (e *luaEngine) shutdownAll() {
	e.cancel()
	e.timersMu.Lock()
	for id, t := range e.timers {
		t.stop()
		delete(e.timers, id)
	}
	e.timersMu.Unlock()

	e.httpSrvsMu.Lock()
	srvs := append([]*http.Server{}, e.httpSrvs...)
	e.httpSrvs = nil
	closers := append([]func(){}, e.closers...)
	e.closers = nil
	e.httpSrvsMu.Unlock()

	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	for _, s := range srvs {
		_ = s.Shutdown(shutCtx)
	}
	cancel()
	for _, c := range closers {
		c()
	}
	e.runningWG.Wait()
}

func (e *luaEngine) installSandbox(L *lua.LState) {
	// Open ONLY safe standard libraries (NO io, NO debug, NO channel, NO package).
	for _, pair := range []struct {
		name string
		fn   lua.LGFunction
	}{
		{lua.BaseLibName, lua.OpenBase},
		{lua.TabLibName, lua.OpenTable},
		{lua.StringLibName, lua.OpenString},
		{lua.MathLibName, lua.OpenMath},
		{lua.CoroutineLibName, lua.OpenCoroutine},
	} {
		L.Push(L.NewFunction(pair.fn))
		L.Push(lua.LString(pair.name))
		L.Call(1, 0)
	}

	// Remove file-loading primitives from Base; keep pure Lua logic intact.
	L.SetGlobal("dofile", lua.LNil)
	L.SetGlobal("loadfile", lua.LNil)
	L.SetGlobal("load", lua.LNil)
	L.SetGlobal("loadstring", lua.LNil)
	L.SetGlobal("module", lua.LNil)
	L.SetGlobal("package", lua.LNil)
	L.SetGlobal("io", lua.LNil)
	L.SetGlobal("debug", lua.LNil)

	// Safe `os` table: time/date/clock/difftime ONLY (no execute/remove/rename/getenv/exit/tmpname).
	L.Push(L.NewFunction(lua.OpenOs))
	L.Push(lua.LString(lua.OsLibName))
	L.Call(1, 1)
	safeOS := L.NewTable()
	if rawOS, ok := L.Get(-1).(*lua.LTable); ok {
		for _, k := range []string{"time", "date", "clock", "difftime"} {
			safeOS.RawSetString(k, rawOS.RawGetString(k))
		}
	}
	L.Pop(1)
	L.SetGlobal("os", safeOS)

	// Redirect print() to structured log output.
	L.SetGlobal("print", L.NewFunction(func(L *lua.LState) int {
		n := L.GetTop()
		parts := make([]string, n)
		for i := 1; i <= n; i++ {
			parts[i-1] = L.ToStringMeta(L.Get(i)).String()
		}
		log.Printf("[lua] %s", strings.Join(parts, "\t"))
		return 0
	}))

	// Scoped require(): loads .lua modules strictly inside RPKG_PKG_DIR via os.Root.
	L.SetGlobal("require", L.NewFunction(e.luaRequire))

	// Expose script CLI arguments as read-only `arg` table (1-indexed).
	argTbl := L.NewTable()
	for i, a := range e.opts.ScriptArgs {
		argTbl.RawSetInt(i+1, lua.LString(a))
	}
	L.SetGlobal("arg", argTbl)

	// Build global `zte` runtime namespace.
	zte := L.NewTable()
	zte.RawSetString("version", lua.LString(Version))
	zte.RawSetString("log", L.NewFunction(func(L *lua.LState) int {
		log.Printf("[lua] %s", L.CheckString(1))
		return 0
	}))

	envTbl := L.NewTable()
	for k, v := range safePluginEnvMap() {
		envTbl.RawSetString(k, lua.LString(v))
	}
	if e.opts.LANIP != "" {
		envTbl.RawSetString("RPKG_LAN_IP", lua.LString(e.opts.LANIP))
	}
	zte.RawSetString("env", envTbl)

	zte.RawSetString("json", e.newLuaJSONModule(L))
	zte.RawSetString("kv", e.newLuaKVModule(L))
	zte.RawSetString("fs", e.newLuaFSModule(L))
	zte.RawSetString("http", e.newLuaHTTPModule(L))
	zte.RawSetString("host", e.newLuaHostModule(L))
	zte.RawSetString("crypto", e.newLuaCryptoModule(L))
	zte.RawSetString("timer", e.newLuaTimerModule(L))

	L.SetGlobal("zte", zte)
}

func (e *luaEngine) luaRequire(L *lua.LState) int {
	name := strings.TrimSpace(L.CheckString(1))
	if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		L.RaiseError("require: 无效的模块名 %q", name)
		return 0
	}
	if cached, ok := e.loadedMods[name]; ok {
		L.Push(cached)
		return 1
	}
	if e.loadingMods[name] {
		L.RaiseError("require %q: 检测到循环依赖", name)
		return 0
	}
	rel := strings.ReplaceAll(name, ".", "/") + ".lua"
	src, err := readScopedFile(e.pkgDirAbs, rel, luaMaxScriptBytes)
	if err != nil {
		// Also try under app/<rel> for standard plugin layout.
		src, err = readScopedFile(e.pkgDirAbs, "app/"+rel, luaMaxScriptBytes)
		if err != nil {
			L.RaiseError("require %q 失败: %v", name, err)
			return 0
		}
	}
	fn, err := L.LoadString(string(src))
	if err != nil {
		L.RaiseError("require %q 语法错误: %v", name, err)
		return 0
	}
	e.loadingMods[name] = true
	defer delete(e.loadingMods, name)
	L.Push(fn)
	L.Call(0, 1)
	res := L.Get(-1)
	if res == lua.LNil {
		res = lua.LTrue
	}
	e.loadedMods[name] = res
	L.Pop(1)
	L.Push(res)
	return 1
}

// --- Lua <-> Go value conversion helpers ---

func goToLua(L *lua.LState, v any) lua.LValue {
	switch x := v.(type) {
	case nil:
		return lua.LNil
	case bool:
		return lua.LBool(x)
	case float64:
		return lua.LNumber(x)
	case float32:
		return lua.LNumber(x)
	case int:
		return lua.LNumber(x)
	case int64:
		return lua.LNumber(x)
	case uint64:
		return lua.LNumber(x)
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return lua.LNumber(f)
		}
		return lua.LString(x.String())
	case string:
		return lua.LString(x)
	case []any:
		t := L.NewTable()
		for i, item := range x {
			t.RawSetInt(i+1, goToLua(L, item))
		}
		return t
	case []string:
		t := L.NewTable()
		for i, item := range x {
			t.RawSetInt(i+1, lua.LString(item))
		}
		return t
	case map[string]any:
		t := L.NewTable()
		for k, item := range x {
			t.RawSetString(k, goToLua(L, item))
		}
		return t
	case map[string]string:
		t := L.NewTable()
		for k, item := range x {
			t.RawSetString(k, lua.LString(item))
		}
		return t
	default:
		return lua.LString(fmt.Sprint(x))
	}
}

func luaToGo(lv lua.LValue, depth int) (any, error) {
	if depth > 32 {
		return nil, errors.New("嵌套深度超过上限（32）")
	}
	switch v := lv.(type) {
	case *lua.LNilType:
		return nil, nil
	case lua.LBool:
		return bool(v), nil
	case lua.LNumber:
		return float64(v), nil
	case lua.LString:
		return string(v), nil
	case *lua.LTable:
		maxN := 0
		strKeys := 0
		numKeys := 0
		var convErr error
		v.ForEach(func(k, _ lua.LValue) {
			if convErr != nil {
				return
			}
			switch kn := k.(type) {
			case lua.LNumber:
				idx := int(kn)
				if float64(idx) == float64(kn) && idx >= 1 {
					numKeys++
					if idx > maxN {
						maxN = idx
					}
				} else {
					strKeys++
				}
			default:
				strKeys++
			}
		})
		if strKeys == 0 && numKeys > 0 && maxN == numKeys {
			arr := make([]any, maxN)
			for i := 1; i <= maxN; i++ {
				item, err := luaToGo(v.RawGetInt(i), depth+1)
				if err != nil {
					return nil, err
				}
				arr[i-1] = item
			}
			return arr, nil
		}
		obj := make(map[string]any)
		v.ForEach(func(k, val lua.LValue) {
			if convErr != nil {
				return
			}
			item, err := luaToGo(val, depth+1)
			if err != nil {
				convErr = err
				return
			}
			obj[k.String()] = item
		})
		if convErr != nil {
			return nil, convErr
		}
		return obj, nil
	default:
		return nil, fmt.Errorf("不支持转换为 JSON 的 Lua 类型: %s", lv.Type().String())
	}
}
