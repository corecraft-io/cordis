# cordis 上游对齐报告（2026-11-28 批次）

> 生成日期：2026-11-29  
> 仓库：`github.com/corecraft-io/cordis`  
> 本批交付：`v0.5.0`（commit `6270dba`）  
> 对齐基线：上游 `cordiverse/cordis` `f8ea3cd`（2026-09-08）→ `7e04ed8`（2026-11-28）

---

## 1. 结论摘要

本轮按用户要求「TypeScript 项目有更新就及时跟进」，对上游 `packages/core` 与 `packages/loader` 做了一次源码级复核，并完成以下工作：

| 维度 | 结果 |
| --- | --- |
| 语义对齐 | 补齐 `internal/config` 每次重载解析、inject 元数据优先级、原地组件替换、局部更新钩子 prepend、入口选项校验、空 isolate 标签、跨组移动配置写回、入口局部 Patch |
| 命名对齐 | 公开 API 从 `Plugin` 系列切到 `Component` / `Use` 系列；新增 `ctx.Std()` / `std:<name>` 命名空间 |
| 测试 | 98 → **108** 项，新增 10 项回归用例；5 个基准保持 |
| 示例 | `example/main.go` 404 → 457 行，新增 Std / Replace / Patch 场景 |
| 验证 | `gofmt` / `go vet` / `go test -race` / Go 1.22.12 / example 冒烟全绿；9 条变异全部变红 |
| CI / 发布 | CI run `46162891410` 双档成功；annotated tag `v0.5.0` 已推送，goproxy.cn `.info` = 200 |
| 有意差异 | JS Proxy / ESM / symbol realm / 源码定位等机制在本 Go 实现中不适用，继续保留为 N/A 并在 README 三态矩阵中说明 |

---

## 2. 背景与方法

### 2.1 触发

用户明确提出：「typescript项目中有更新的话，也要及时跟进」。经确认后选择：

1. **现在做新一轮对齐**（而非只建定期检查）；
2. 对 `plugin → component`、官方服务进入 `std` 命名空间等破坏性改名采取**同步改名**（而非只保留旧命名）。

### 2.2 方法

1. 用 GitHub API 列出上游自 `f8ea3cd` 以来 `packages/core`、`packages/loader` 的提交；
2. 用 jsdelivr CDN 拉取当前源码与测试（`raw.githubusercontent.com` 在本机超时，不用）；
3. 两个只读分析代理并行产出差距清单，按 **P0 语义缺口 / P1 API 与结构 / P2 命名与文档 / N-A** 分组；
4. 逐项实现 + 回归测试 + 变异验证；最后统一改名、跑全量验证、提交、CI、发版。

### 2.3 范围

| 上游包 | 处理 |
| --- | --- |
| `packages/core` | 全量对齐可迁移语义 |
| `packages/loader` | 全量对齐可迁移语义 |
| `packages/logger` / `packages/timer` | Go 侧已有对应实现（日志子系统 / timer 效果），本次无新增缺口 |
| `packages/http` / `fs` / `hmr` / `server-proxy` / `create` | 本 Go 项目未实现这些包，按 N/A 处理 |

---

## 3. 上游关键变更与处置

| 上游提交 | 主题 | 本轮处置 |
| --- | --- | --- |
| `1431598` | resolve plugin config on every reload | 新增 `internal/config` waterfall + `rawConfig` |
| `7e9eb09` | 注入元数据在 intercept 前合并 | `f.meta` 作为最低优先级拦截层 |
| `74b7905` | `registry.replace()` | `Registry.Replace`，epoch revision 递增 |
| `a6a38a0` | `DisposableList.unshift()` | 局部 `internal/update` 钩子支持 `Prepend` |
| `1a6df96` / `67538f6` / `3e159c0` | 入口选项校验与错误定位 | 实现可达校验子集；源码行列定位 N-A（Go 无配置源解析） |
| `b109a1a` | 空字符串 isolate 标签 | 空标签作为独立共享域 `@` |
| `bb3bf8a` / `8dbd5d3` | 跨组移动入口归属 | 配置源写回 + 已有子树同步摘除 |
| `1378a9c` | isolate maps | Go 用字符串标签键，效果等价，继续 N/A symbol realm |
| `7dfd921` | `plugin` → `component` | 公开 API 改名，旧名保留 deprecated 别名 |
| `279ac22` | 官方服务进 `std` 命名空间 | `ctx.Std()` / `std:<name>` / `ProvideStd` |
| `1d9ad95` | `disabled` 里的 `!!js` 表达式 | Go 无 JS 求值，N/A |
| `34c8ac5` | 移除 `cordis:` 内置 specifier | Go 无 ESM，保留内置表解析分组组件，N/A |
| `2bca227` | 分发中注销监听器仍需跳过 | 上一批 `690bed9` 已修复，本轮未重复 |

---

## 4. 落地内容

### 4.1 Core 语义

- **`internal/config`**：`Fiber.execute()` 每次加载都走一次 waterfall，链尾才调用 `Component.Validate`。`rawConfig` 保留声明原文，`config` 保存本次解析结果。注册期仍先解析一次以维持错误契约。
  ```go
  func (f *Fiber) resolve() (any, error) {
      var resolveErr error
      cfg := f.ctx.Waterfall("internal/config", func() any {
          resolved, err := resolveConfig(f.runtime.plugin, f.rawConfig)
          if err != nil { resolveErr = err; return nil }
          return resolved
      }, f)
      if resolveErr != nil { return nil, resolveErr }
      return cfg, nil
  }
  ```
- **inject 元数据优先级**：`f.meta` 收集 inject 中的非 nil 配置，追加到 `InterceptOf` 层数组的**末尾**（数组尾 = 最远层）。显式 `Intercept` 覆盖它，方向不再反置。
- **`Registry.Replace`**：原地替换组件定义，复用 Fiber（uid、效果位置、注册表位置不变），递增 epoch revision 强制完整重载，旧组件身份通过 `aliases` 解析到接替者。
  ```go
  func (r *Registry) Replace(old, next *Component) ([]*Fiber, error)
  ```
- **局部更新钩子 prepend**：`ListenOptions{Prepend: true}` 现在会透传到 fiber 局部链，连续 prepend 时后注册的更靠前（顺序 `d, b, a, c`）。
- **并行错误文案**：`Parallel` 聚合错误带上事件名，形如 `one or more listeners of event "x" failed: ...`。

### 4.2 Loader 语义

- **入口选项校验**：`validateEntryOptions` 拒绝 ID 含 `:`、必填名为空、isolate 标签非 `bool/string`。字段类型本身由 Go 类型系统保证。
- **空 isolate 标签**：`realmKey("")` 返回 `"@"`，成为与默认域隔离的独立共享域。
- **跨组移动写回**：`EntryTree.Update` 在 `moved` 时同步改写来源组与目标组的 `Config`，并写回 `Loader.Load` 持有的根配置切片元素；再次 `Load` 不会回滚移动。
- **局部 Patch**：
  ```go
  type EntryPatch struct {
      Name, Config, Group, Disabled, Inject, Isolate, Intercept, Parent, Position ...
  }
  func (t *EntryTree) Patch(id string, patch EntryPatch) error
  func (l *Loader) Patch(id string, patch EntryPatch) error
  ```
  nil 成员表示不改该字段，整体替换仍用 `Update`。

### 4.3 命名与 std 命名空间

| 旧名（deprecated 别名，仍可用） | 新名（推荐） |
| --- | --- |
| `cordis.Plugin` | `cordis.Component` |
| `ctx.Plugin(comp, cfg)` | `ctx.Use(comp, cfg)` |
| `ctx.PluginInject` | `ctx.UseInject` |
| `Registry.Plugin` / `Registry.PluginInject` | `Registry.Use` / `Registry.UseInject` |
| `Runtime.Plugin()` | `Runtime.Component()` |
| `RegistryItem.Plugin` | `RegistryItem.Component` |
| `ErrInvalidPlugin` | `ErrInvalidComponent` |

Go 没有 Proxy，无法写成 `ctx.std.fs`，因此用显式访问器表达 std 命名空间：

```go
ctx.ProvideStd("demo", value, nil)   // 注册 std:demo
v, ok := ctx.Std().Get("demo")       // 解析 std:demo
ctx.Std().Logger()                   // 内置日志器
```

> 注意：上游内部事件名 `internal/plugin` 未随之改名，本实现保持不变。

### 4.4 测试、示例与文档

新增 10 项测试：

| 测试 | 覆盖 |
| --- | --- |
| `TestInjectMetadataYieldsToIntercept` | inject 元数据最低优先级 |
| `TestConfigResolvedOnEveryReload` | 每次 reload 重新解析配置 |
| `TestInternalConfigInterception` | `internal/config` 改写配置 |
| `TestRegistryReplaceKeepsFiberIdentity` | 原地替换保留 uid / 效果 |
| `TestInternalUpdatePrependOrder` | 局部钩子 prepend 顺序 |
| `TestStdNamespaceAndDeprecatedAliases` | std 命名空间与旧名别名 |
| `TestLoaderOptionsValidation` | 入口选项校验 |
| `TestLoaderEmptyIsolateLabel` | 空 isolate 标签 |
| `TestLoaderTransferSurvivesReload` | 跨组移动写回配置源 |
| `TestLoaderPatchKeepsOtherFields` | 局部 Patch 保留其他字段 |

示例新增「上游跟进：Std / Replace / Patch」场景，实测输出：

```text
== 上游跟进：Std / Replace / Patch ==
   ctx.Std().Get("demo") = std-value
   Replace 保留 uid=13，效果为 [v2]
   Patch 后入口配置：postgres://tenant-a?pool=12
```

中英两份 README 已同步：108 项测试、新 API 说明、改名映射、跟进基线和文件行数。

---

## 5. 验证证据

### 5.1 常规验证

| 检查 | 结果 |
| --- | --- |
| `gofmt -l .` | 无输出 |
| `go vet ./...` | 通过 |
| `go test -race ./...` | 通过 |
| `GOTOOLCHAIN=go1.22.12 go test ./...` | 通过 |
| `go test -list '^Test'` | 108 项 |
| `go test -list '^Benchmark'` | 5 项 |
| `go run ./example` | 退出码 0 |
| CI run `46162891410` | Go 1.22.x + stable 全绿 |

### 5.2 变异验证（9 条全部变红）

| 编号 | 变异点 | 目标测试 |
| --- | --- | --- |
| M1 | 跳过 `execute` 里的 `f.resolve()` | `TestConfigResolvedOnEveryReload` |
| M2 | 把 inject meta 放到拦截层数组头 | `TestInjectMetadataYieldsToIntercept` |
| M3 | `Replace` 不切换 `f.runtime` | `TestRegistryReplaceKeepsFiberIdentity` |
| M4 | 忽略局部钩子的 `prepend` | `TestInternalUpdatePrependOrder` |
| M5 | 恢复空 isolate 标签退化 | `TestLoaderEmptyIsolateLabel` |
| M6 | 跳过 ID 分隔符校验 | `TestLoaderOptionsValidation` |
| M7 | `mutateGroupConfig` 提前返回 | `TestLoaderTransferSurvivesReload` |
| M8 | Patch 清空 `Name` | `TestLoaderPatchKeepsOtherFields` |
| M9 | `Std.Get` 去掉 `std:` 前缀 | `TestStdNamespaceAndDeprecatedAliases` |

> M8 首版变异改的是 `if patch.Name != nil` 内部，而测试并未传 Name，因此「没变红」只说明变异无效。改为在 `opt := e.options` 后强制 `opt.Name = ""` 后才变红。教训：**变异必须对准被测分支的实际执行路径**。

### 5.3 发布状态

| 项 | 值 |
| --- | --- |
| 提交 | `6270dba feat!: follow upstream core/loader changes and rename Component API` |
| 上一批提交 | `690bed9 fix(events): skip listeners unregistered during dispatch` |
| Tag | `v0.5.0`（annotated，指向 `6270dba`，已推 origin） |
| goproxy.cn | `@v/v0.5.0.info` = 200；`@latest` 仍显示 `v0.4.1`（缓存延迟，直接指定版本可用） |

---

## 6. 有意差异与 N/A

| 上游机制 | 本实现 | 理由 |
| --- | --- | --- |
| `Context` 是 Proxy，支持 `ctx.foo` 属性读服务 | 显式 `Get` / `Provide` / `Std()` | Go 无 Proxy；`associate` / `invoke` / `decorator` 测试属 N/A |
| `symbol` 事件名、prototype 属性名事件 | 仅字符串事件名 | Go map 无原型链，`__proto__` / `toString` 污染不会发生 |
| `symbol` realm 与引用计数 GC | 字符串标签 `#id` / `@label` | 入口注销即无残留，不需要 GC |
| `!!js` 表达式、`eval` 作用域 | `Entry.Evaluate` 仅 `${env:NAME}` | Go 无 JS 求值器，不发明私有语法 |
| `cordis:` 内置 specifier、`resolve.mjs` | 内置组件表 + resolver 回调 | Go 无 ESM |
| 配置错误的源码行列定位 | 记录入口 ID 与字段路径 | Go 侧没有统一配置文件解析器与 source map |
| `http` / `fs` / `hmr` / `server-proxy` 包 | 未实现 | 本仓库只覆盖组件模型与 loader |

---

## 7. 下游迁移提示

以 insula 为例：

- 它目前钉 `github.com/corecraft-io/cordis v0.2.0`。升级到 `v0.5.0` 时，旧的 `cordis.Plugin` / `ctx.Plugin` / `PluginInject` 调用仍能编译（deprecated 别名），不会被立即打断。
- 建议按第 4.3 节映射表逐步迁移到 `Component` / `Use` / `UseInject`，再去掉别名依赖。
- 新增的 `internal/config` 会在每次 reload 时调用 `Validate`；若下游 `Validate` 有副作用或非幂等，需先改为纯函数。
- 跨组移动现在会写回配置源，依赖「移动后再 Load 会回滚」这一行为的代码需要更新。

---

## 8. 后续跟进办法

```bash
# 查看上游 core / loader 自某基线以来的新提交
gh api 'repos/cordiverse/cordis/commits?path=packages/core&since=<BASE_DATE>T00:00:00Z&per_page=100' \
  --jq '.[] | [.sha[0:7], .commit.author.date[0:10], (.commit.message | split("\n")[0])] | @tsv'
gh api 'repos/cordiverse/cordis/commits?path=packages/loader&since=<BASE_DATE>T00:00:00Z&per_page=100' \
  --jq '.[] | [.sha[0:7], .commit.author.date[0:10], (.commit.message | split("\n")[0])] | @tsv'

# 拉当前源码与测试（raw.githubusercontent.com 在本机超时）
curl -sS 'https://cdn.jsdelivr.net/gh/cordiverse/cordis@main/packages/core/src/events.ts'
```

建议下次复核时把本报告的基线 `7e04ed8` 作为新起点；若上游又发破坏性改动，重复本轮的「差距清单 → 语义实现 → 测试 + 变异 → 改名 → 全量验证 → 发版」流程。

---

## 9. 附录：本轮变更文件

| 文件 | 变更要点 |
| --- | --- |
| `cordis.go` | `Component` / deprecated `Plugin` / `ErrInvalidComponent` |
| `context.go` | `Use` / `UseInject` / `Std` / inject meta 合并顺序 |
| `fiber.go` | `rawConfig` / `resolve` / epoch revision / prepend 局部钩子 |
| `registry.go` | `Use` / `UseInject` / `Replace` / aliases / `RegistryItem.Component` |
| `events.go` | 局部钩子 prepend 路由、并行错误文案 |
| `loader.go` | 入口校验 / 空 isolate 标签 / 配置写回 / `EntryPatch` |
| `cordis_test.go` / `loader_test.go` 等 | 新增 10 项回归测试并适配新命名 |
| `example/main.go` | Std / Replace / Patch 场景 |
| `README.md` / `README.zh-CN.md` | 108 项测试、新 API、改名映射、跟进基线 |
