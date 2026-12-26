package applet

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"time"

	lua "github.com/yuin/gopher-lua"
)

func (e *luaEngine) newLuaHostModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	getPath := func(path string) lua.LGFunction {
		return func(L *lua.LState) int {
			ctx := L.Context()
			if ctx == nil {
				ctx = e.ctx
			}
			val, err := e.host.GetPath(ctx, path)
			if err != nil {
				L.Push(lua.LNil)
				L.Push(lua.LString(err.Error()))
				return 2
			}
			L.Push(goToLua(L, val))
			return 1
		}
	}
	mod.RawSetString("devices", L.NewFunction(getPath("/v1/devices")))
	mod.RawSetString("network", L.NewFunction(getPath("/v1/network")))
	mod.RawSetString("plugins", L.NewFunction(getPath("/v1/plugins")))
	mod.RawSetString("notify", L.NewFunction(func(L *lua.LState) int {
		var title, body, level, event string
		if tbl, ok := L.Get(1).(*lua.LTable); ok {
			title = luaTableString(tbl, "title")
			body = luaTableString(tbl, "body")
			level = luaTableString(tbl, "level")
			event = luaTableString(tbl, "event")
		} else {
			title = L.CheckString(1)
			body = L.OptString(2, "")
			level = L.OptString(3, "info")
			event = L.OptString(4, "")
		}
		ctx := L.Context()
		if ctx == nil {
			ctx = e.ctx
		}
		if err := e.host.Notify(ctx, title, body, level, event); err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LBool(true))
		return 1
	}))
	mod.RawSetString("summary", L.NewFunction(func(L *lua.LState) int {
		text := L.CheckString(1)
		ctx := L.Context()
		if ctx == nil {
			ctx = e.ctx
		}
		if err := e.host.Summary(ctx, text); err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LBool(true))
		return 1
	}))
	return mod
}

func (e *luaEngine) newLuaCryptoModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	mod.RawSetString("sha256", L.NewFunction(func(L *lua.LState) int {
		sum := sha256.Sum256([]byte(L.CheckString(1)))
		L.Push(lua.LString(hex.EncodeToString(sum[:])))
		return 1
	}))
	mod.RawSetString("hmac_sha256", L.NewFunction(func(L *lua.LState) int {
		key := []byte(L.CheckString(1))
		msg := []byte(L.CheckString(2))
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write(msg)
		L.Push(lua.LString(hex.EncodeToString(mac.Sum(nil))))
		return 1
	}))
	mod.RawSetString("base64_encode", L.NewFunction(func(L *lua.LState) int {
		L.Push(lua.LString(base64.StdEncoding.EncodeToString([]byte(L.CheckString(1)))))
		return 1
	}))
	mod.RawSetString("base64_decode", L.NewFunction(func(L *lua.LState) int {
		raw, err := base64.StdEncoding.DecodeString(L.CheckString(1))
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LString(string(raw)))
		return 1
	}))
	mod.RawSetString("random_hex", L.NewFunction(func(L *lua.LState) int {
		n := L.OptInt(1, 16)
		if n < 1 || n > 64 {
			L.ArgError(1, "random_hex 字节数必须为 1..64")
			return 0
		}
		buf := make([]byte, n)
		if _, err := rand.Read(buf); err != nil {
			L.RaiseError("random_hex: %v", err)
			return 0
		}
		L.Push(lua.LString(hex.EncodeToString(buf)))
		return 1
	}))
	return mod
}

func (e *luaEngine) newLuaTimerModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	register := func(every bool) lua.LGFunction {
		return func(L *lua.LState) int {
			ms := L.CheckInt(1)
			fn := L.CheckFunction(2)
			if ms < luaMinTimerMs {
				L.ArgError(1, "定时间隔至少为 200ms")
				return 0
			}
			e.timersMu.Lock()
			if len(e.timers) >= luaMaxTimers {
				e.timersMu.Unlock()
				L.RaiseError("定时器数量超过上限（%d）", luaMaxTimers)
				return 0
			}
			id := e.nextTimer.Add(1)
			spec := &luaTimerSpec{
				id:       id,
				every:    every,
				interval: time.Duration(ms) * time.Millisecond,
				fn:       fn,
				stopCh:   make(chan struct{}),
			}
			e.timers[id] = spec
			started := e.started.Load()
			e.timersMu.Unlock()

			if started {
				e.launchTimer(spec)
			}
			L.Push(L.NewFunction(func(L *lua.LState) int {
				e.timersMu.Lock()
				delete(e.timers, id)
				e.timersMu.Unlock()
				spec.stop()
				return 0
			}))
			return 1
		}
	}
	mod.RawSetString("every", L.NewFunction(register(true)))
	mod.RawSetString("after", L.NewFunction(register(false)))
	return mod
}
