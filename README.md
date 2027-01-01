# zteplus-plugin-runtime（已归档 · 已合并至 `zteplus-plugin-box`）

> [!WARNING]
> **本仓库已归档下架。** 为避免 256 MiB 紧凑内存路由器上同时安装两套底座导致 `/var/run/zteplus/.exec-cache` 空间翻倍，全部开放通用运行底座源码、Bug 修复与新能力（`v1.1.0+`：8 个通用微工具 `lua` / `httpd` / `proxy` / `qr` / `fetch` / `json` / `kv` / `notify`、Lua 5.1 安全沙箱、宿主只读 `traffic()`/`dns()`/`system()` 桥、受控反代与 WebSocket/管理端 SSE）已合并至唯一官方公共底座：
>
> 👉 **[`MiohalationM/zteplus-plugin-box`（`v2.6.0+`）](https://github.com/MiohalationM/zteplus-plugin-box)**
>
> - **已有用户**：在 ZTEPlus 插件页直接安装或升级 **`zteplus-box` `v2.6.0+`** 即可，可按需卸载旧版 `zteplus-runtime`。
> - **社区插件开发者**：请将 `manifest.json` 依赖声明统一指向 `zteplus-box`（`>= 2.6.0`），开发指南与模板见 [ZTEPlus 插件索引](https://github.com/MiohalationM/zteplus/tree/main/plugins) 与 [`lua-starter`](https://github.com/MiohalationM/zteplus/tree/main/plugins/lua-starter)。

---

## 历史说明

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**`zteplus-runtime`** 是面向 ZTEPlus 社区插件的**开放通用运行时底座**（RPKG v1.1 `kind: "runtime"` + `entry_mode: "xz_runtime"`）。

它的目标是解决嵌入式路由器闪存与内存紧张的痛点：社区开发者不必为每个小插件单独编译携带 `~2 MiB` Go 运行时的二进制，也无需向官方申请白名单收录，只需依赖本底座（或已内置同等能力的 **`zteplus-box v2.5.0+`**），就能写出仅 **`6–20 KiB`** 的完整带 Web 界面、HTTPS 请求、持久化存储、定时任务与宿主能力桥的插件——同时完整保留 RPKG 独立进程、独立 cgroup 内存限额与零签名耦合。

## 两个官方底座如何选择？

| 底座 | 适用用户 | 内置能力 |
|---|---|---|
| [**`zteplus-box v2.5.0+`**](https://github.com/MiohalationM/zteplus-plugin-box) | 同时使用官方插件与社区插件（最省闪存，只需装这 1 个） | 9 款官方插件 + 全部 6 个社区通用命令（`lua` / `httpd` / `fetch` / `json` / `kv` / `notify`） |
| **`zteplus-runtime`**（本仓库） | 不装官方插件、只需要最轻通用底座 | 仅含 6 个社区通用命令（`~2.2 MiB`） |

> 两款底座对外暴露的命令、参数、Lua API 与 `--has <cmd>` 探测协议 **100% 一致**。社区插件推荐在 `manifest.json` 声明依赖 `zteplus-box`（`>= 2.5.0`，现网 `v2.2+` / `v2.3.5` 面板已支持一键自动顺带安装）或 `zteplus-runtime`（`>= 1.0.0`），并在 `bin/run.sh` 通过 `$RPKG_DEP_BIN` 调用。

## 6 个内置通用命令

### Layer 1 · 零脚本微工具（纯 Shell / HTML 插件直接调用）

| 命令 | 用途 | 常用示例 |
|---|---|---|
| `httpd` | 托管 `RPKG_ADMIN_SOCKET`（`0600`）静态页 + `/health` + `/api/config` 原子 JSON 配置读写 | `exec "$RPKG_DEP_BIN" httpd --web "$RPKG_PKG_DIR/web"` |
| `fetch` | 带系统 CA、代理环境变量与 4 MiB 上限的 HTTPS 客户端 | `"$RPKG_DEP_BIN" fetch -f --timeout 10s https://example.com` |
| `json` | JSON 查询 / 改写 / 删除 / 格式化（替代 `jq`） | `"$RPKG_DEP_BIN" json get a.b.0 < data.json` |
| `kv` | 限域 `RPKG_DATA_DIR/kv.json` 的原子键值存储（含空间底线校验） | `"$RPKG_DEP_BIN" kv set last_ip 1.2.3.4` |
| `notify` | 一行调用宿主通知中心或更新插件状态摘要 | `"$RPKG_DEP_BIN" notify --title "提醒" --body "已同步"` |

### Layer 2 · 安全沙箱 Lua 5.1 引擎（`lua <entry.lua>`）

适合完整后台服务、定时同步、自定义 API、设备联动与告警网关：

```sh
#!/bin/sh
set -eu
exec "${RPKG_DEP_BIN:?missing runtime}" lua "$RPKG_PKG_DIR/app/main.lua"
```

内置全局对象 **`zte`**：

- **`zte.http.serve_admin(opts)`**：自动监听 `RPKG_ADMIN_SOCKET`（`0600`）或 `127.0.0.1:$RPKG_ADMIN_PORT`；`web_dir` 静态文件由 Go 直接托管不阻塞 Lua，默认提供 `GET /health -> 204`；API 请求回调 `handler(req)` 返回 `{ status = 200, json = { ... } }` 或 `{ status = 200, body = "..." }`。
- **`zte.http.serve_lan(port, opts)`**：严格仅绑定 `RPKG_LAN_IP:<port>`（`1024–65535`）并校验局域网同网段来源（非同网段直接返回 `403`）。
- **`zte.http.fetch(url_or_opts)`**：支持 `http`/`https`、自定义方法/请求头/JSON Body、代理环境变量、系统 CA、超时（默认 15s，上限 60s）与响应体上限（默认 4 MiB，上限 8 MiB）。
- **`zte.kv`**：`get(k)`、`set(k, v)`、`del(k)`、`all()`，原子 `0600` 落盘 `RPKG_DATA_DIR/kv.json`。
- **`zte.fs`**：`read_data(path)`、`write_data(path, str)`、`remove_data(path)`、`list_data(dir?)`、`read_pkg(path)`；底层全部通过 Go `os.Root` 强限域，防路径穿越与符号链接逃逸，写入前强制核验 `/Plugin ≥ 2.5 MiB`（USB `≥ 64 MiB`）空间底线。
- **`zte.host`**：`devices()`、`network()`、`plugins()`、`notify(title, body, level?, event?)`、`summary(text)`；严格直连本机回环 `RPKG_HOST_API` 并受宿主颁发的 `RPKG_HOST_TOKEN` 权限集合约束（令牌不向 Lua 明文暴露）。
- **`zte.json`**（`encode` / `decode`）、**`zte.crypto`**（`sha256` / `hmac_sha256` / `base64_encode` / `base64_decode` / `random_hex`）、**`zte.timer`**（`every(ms, fn)` / `after(ms, fn)`，上限 16 个）、**`zte.env`**（仅白名单 `RPKG_*` 元数据）、**`require("mod")`**（仅加载 `RPKG_PKG_DIR` 内 `.lua` 模块）。

### 安全边界

- 默认禁用 Lua 的 `io`、`debug`、`package`、`dofile`、`loadfile`、`load`、`loadstring`、`os.execute`、`os.remove`、`os.rename`、`os.getenv`、`os.exit`（保留安全的 `os.time` / `os.date` / `os.clock` / `os.difftime`）。
- 单事件循环串行调度 Lua 回调，每次调用带独立超时上下文（死循环自动中止，不卡死路由器 CPU），默认自动应用 `GOMEMLIMIT=22MiB` 与 `GOMAXPROCS=1`。

## 本地验证与可复现构建

```bash
export ZTEPLUS_ROOT=/path/to/zteplus
bash verify.sh
bash pack.sh ./zteplus-runtime-1.0.0-arm64.rpkg
```

## 许可

MIT License（见 [LICENSE](LICENSE)）。内置纯 Go Lua 5.1 引擎 `github.com/yuin/gopher-lua`（MIT，见 [THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt)）。
