package applet

import (
	"encoding/json"

	lua "github.com/yuin/gopher-lua"
)

func (e *luaEngine) newLuaJSONModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	mod.RawSetString("decode", L.NewFunction(func(L *lua.LState) int {
		raw := L.CheckString(1)
		var doc any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(goToLua(L, doc))
		return 1
	}))
	mod.RawSetString("encode", L.NewFunction(func(L *lua.LState) int {
		val := L.CheckAny(1)
		goVal, err := luaToGo(val, 0)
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
		L.Push(lua.LString(string(raw)))
		return 1
	}))
	return mod
}

func (e *luaEngine) newLuaKVModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	mod.RawSetString("get", L.NewFunction(func(L *lua.LState) int {
		key := L.CheckString(1)
		v, ok, err := e.kv.Get(key)
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		if !ok {
			L.Push(lua.LNil)
			return 1
		}
		L.Push(goToLua(L, v))
		return 1
	}))
	mod.RawSetString("set", L.NewFunction(func(L *lua.LState) int {
		key := L.CheckString(1)
		goVal, err := luaToGo(L.CheckAny(2), 0)
		if err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		if err := e.kv.Set(key, goVal); err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LBool(true))
		return 1
	}))
	mod.RawSetString("del", L.NewFunction(func(L *lua.LState) int {
		key := L.CheckString(1)
		if err := e.kv.Delete(key); err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LBool(true))
		return 1
	}))
	mod.RawSetString("all", L.NewFunction(func(L *lua.LState) int {
		m, err := e.kv.All()
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(goToLua(L, m))
		return 1
	}))
	return mod
}

func (e *luaEngine) newLuaFSModule(L *lua.LState) *lua.LTable {
	mod := L.NewTable()
	mod.RawSetString("read_data", L.NewFunction(func(L *lua.LState) int {
		rel := L.CheckString(1)
		data, err := readScopedFile(e.dataDir, rel, defaultMaxDataFileBytes)
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LString(string(data)))
		return 1
	}))
	mod.RawSetString("write_data", L.NewFunction(func(L *lua.LState) int {
		rel := L.CheckString(1)
		content := L.CheckString(2)
		if err := writeScopedFileAtomic(e.dataDir, rel, []byte(content), defaultMaxDataFileBytes); err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LBool(true))
		return 1
	}))
	mod.RawSetString("remove_data", L.NewFunction(func(L *lua.LState) int {
		rel := L.CheckString(1)
		if err := removeScopedFile(e.dataDir, rel); err != nil {
			L.Push(lua.LBool(false))
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LBool(true))
		return 1
	}))
	mod.RawSetString("list_data", L.NewFunction(func(L *lua.LState) int {
		rel := L.OptString(1, ".")
		items, err := listScopedDir(e.dataDir, rel)
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(goToLua(L, items))
		return 1
	}))
	mod.RawSetString("read_pkg", L.NewFunction(func(L *lua.LState) int {
		rel := L.CheckString(1)
		data, err := readScopedFile(e.pkgDirAbs, rel, defaultMaxDataFileBytes)
		if err != nil {
			L.Push(lua.LNil)
			L.Push(lua.LString(err.Error()))
			return 2
		}
		L.Push(lua.LString(string(data)))
		return 1
	}))
	return mod
}
