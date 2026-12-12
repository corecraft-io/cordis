package cordis_test

import (
	"fmt"
	"testing"
	"time"

	cordis "github.com/corecraft-io/cordis"
)

// loaderHarness loader 测试脚手架：内置插件目录 + 变更日志。
type loaderHarness struct {
	t       *testing.T
	app     *cordis.App
	loader  *cordis.Loader
	plugins map[string]*cordis.Component
	changes []cordis.EntryChange
}

func newLoaderHarness(t *testing.T) *loaderHarness {
	t.Helper()
	h := &loaderHarness{t: t, app: cordis.New(), plugins: map[string]*cordis.Component{}}
	h.loader = cordis.NewLoader(h.app, func(name string) (*cordis.Component, error) {
		if p, ok := h.plugins[name]; ok {
			return p, nil
		}
		return nil, fmt.Errorf("unknown plugin %q", name)
	})
	h.loader.Tree().OnCommit(func(c cordis.EntryChange) {
		h.changes = append(h.changes, c)
	})
	return h
}

func (h *loaderHarness) close() { h.app.Close() }

func TestLoaderBasicLoad(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var applied int
	h.plugins["demo"] = &cordis.Component{
		Name: "demo",
		Apply: func(ctx *cordis.Context, config any) error {
			applied++
			if config != "hello" {
				return fmt.Errorf("unexpected config: %v", config)
			}
			return nil
		},
	}

	h.loader.Load([]cordis.EntryOptions{
		{ID: "main", Name: "demo", Config: "hello"},
	})

	e, err := h.loader.Tree().Resolve("main")
	if err != nil {
		t.Fatal(err)
	}
	if e.Fiber() == nil || e.Fiber().State() != cordis.StateActive {
		t.Fatalf("entry fiber should be active: %v", e.Fiber())
	}
	if applied != 1 {
		t.Fatalf("apply count: %d", applied)
	}

	// 再次 Load 相同配置：无变更，不重载。
	h.loader.Load([]cordis.EntryOptions{
		{ID: "main", Name: "demo", Config: "hello"},
	})
	if applied != 1 {
		t.Fatalf("unchanged config must not reload: %d", applied)
	}
}

func TestLoaderReconcile(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var log []string
	h.plugins["a"] = &cordis.Component{
		Name: "a",
		Apply: func(ctx *cordis.Context, _ any) error {
			log = append(log, "a+")
			_, err := ctx.Effect("e", func() (cordis.Dispose, error) {
				return func() { log = append(log, "a-") }, nil
			})
			return err
		},
	}
	h.plugins["b"] = &cordis.Component{
		Name: "b",
		Apply: func(ctx *cordis.Context, _ any) error {
			log = append(log, "b+")
			return nil
		},
	}

	h.loader.Load([]cordis.EntryOptions{
		{ID: "1", Name: "a"},
		{ID: "2", Name: "b"},
	})
	if fmt.Sprint(log) != fmt.Sprint([]string{"a+", "b+"}) {
		t.Fatalf("initial load: %v", log)
	}

	// 协调：移除 1、保留 2、新增 3。
	log = nil
	h.loader.Load([]cordis.EntryOptions{
		{ID: "2", Name: "b"},
		{ID: "3", Name: "a"},
	})
	want := []string{"a-", "a+"}
	if fmt.Sprint(log) != fmt.Sprint(want) {
		t.Fatalf("reconcile: %v", log)
	}
	if _, err := h.loader.Tree().Resolve("1"); err == nil {
		t.Fatal("entry 1 should be removed")
	}
	if e, err := h.loader.Tree().Resolve("3"); err != nil || e.Fiber() == nil {
		t.Fatalf("entry 3 should exist and be loaded: %v %v", e, err)
	}
}

func TestLoaderConfigReload(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var seen []any
	h.plugins["cfg"] = &cordis.Component{
		Name: "cfg",
		Apply: func(ctx *cordis.Context, config any) error {
			seen = append(seen, config)
			return nil
		},
	}

	h.loader.Load([]cordis.EntryOptions{{ID: "m", Name: "cfg", Config: 1}})
	h.loader.Load([]cordis.EntryOptions{{ID: "m", Name: "cfg", Config: 2}})
	if fmt.Sprint(seen) != fmt.Sprint([]any{1, 2}) {
		t.Fatalf("config reload: %v", seen)
	}

	// 回写断言：fiber 内部 Update 的配置应同步回入口。
	e, _ := h.loader.Tree().Resolve("m")
	h.app.DoSync(func(ctx *cordis.Context) {
		e.Fiber().Update(3)
	})
	h.app.Wait()
	if e.Options().Config != 3 {
		t.Fatalf("config writeback: %v", e.Options().Config)
	}
}

func TestLoaderGroup(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var log []string
	h.plugins["leaf"] = &cordis.Component{
		Name: "leaf",
		Apply: func(ctx *cordis.Context, _ any) error {
			log = append(log, "leaf+")
			_, err := ctx.Effect("e", func() (cordis.Dispose, error) {
				return func() { log = append(log, "leaf-") }, nil
			})
			return err
		},
	}

	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "c1", Name: "leaf"},
			{ID: "c2", Name: "leaf"},
		}},
	})
	if fmt.Sprint(log) != fmt.Sprint([]string{"leaf+", "leaf+"}) {
		t.Fatalf("group load: %v", log)
	}

	// 分组配置更新：移除 c1，保留 c2。
	log = nil
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "c2", Name: "leaf"},
		}},
	})
	if fmt.Sprint(log) != fmt.Sprint([]string{"leaf-"}) {
		t.Fatalf("group reconcile: %v", log)
	}

	// 全路径解析。
	if _, err := h.loader.Tree().Resolve("g:c2"); err != nil {
		t.Fatalf("resolve nested: %v", err)
	}

	// 禁用分组 → 子入口级联下线。
	log = nil
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Disabled: true, Config: []cordis.EntryOptions{
			{ID: "c2", Name: "leaf"},
		}},
	})
	if fmt.Sprint(log) != fmt.Sprint([]string{"leaf-"}) {
		t.Fatalf("disable cascade: %v", log)
	}
}

// 回归（M-1 交互 + 审查测试缺口）：分组入口的空间声明变化
// （isolate）走 ctxChanged 完整重建路径——旧子树必须被同步摘下，
// 否则重建时新子入口会与旧子入口在短 ID 索引上冲突而被查重拒绝。
func TestLoaderGroupIsolateRebuild(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var applied int
	h.plugins["leaf"] = &cordis.Component{
		Name: "leaf",
		Apply: func(ctx *cordis.Context, _ any) error {
			applied++
			_, err := ctx.Provide("leaf", applied, nil)
			return err
		},
	}

	child := []cordis.EntryOptions{{ID: "x", Name: "leaf"}}
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Config: child},
	})
	e, err := h.loader.Tree().Resolve("g")
	if err != nil {
		t.Fatal(err)
	}
	f0 := e.Fiber()
	if f0 == nil || applied != 1 {
		t.Fatalf("initial load: fiber=%v applied=%d", f0, applied)
	}

	// 入口级 isolate 声明变化 → 上下文重建：分组 Fiber 与整个子树
	// 以新声明重新实例化，旧实例完整下线。
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Isolate: map[string]any{"leaf": "realm-a"}, Config: child},
	})
	f1 := e.Fiber()
	if f1 == nil || f1 == f0 {
		t.Fatalf("isolate change must rebuild the group fiber: %v -> %v", f0, f1)
	}
	if applied != 2 {
		t.Fatalf("child must be re-instantiated under the new context: applied=%d", applied)
	}
	ce, err := h.loader.Tree().Resolve("g:x")
	if err != nil {
		t.Fatalf("subgroup child must survive the rebuild: %v", err)
	}
	if ce.Fiber() == nil || ce.Fiber().State() != cordis.StateActive {
		t.Fatalf("rebuilt child should be active, got %v", ce.Fiber())
	}
	// 旧子入口的索引不得残留（短 ID 索引与树结构保持一致）。
	if cur := h.loader.Tree().Root(); len(cur.Children()) != 1 {
		t.Fatalf("root should hold exactly the group entry: %d", len(cur.Children()))
	}
}

// 回归（N-3）：分组配置类型错误（非 []EntryOptions）不得被
// 静默当成空列表——那会把一次配置笔误放大成整棵子树下线。
func TestLoaderGroupConfigTypeError(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["leaf"] = &cordis.Component{
		Name:  "leaf",
		Apply: func(ctx *cordis.Context, _ any) error { return nil },
	}
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "c", Name: "leaf"},
		}},
	})
	g, err := h.loader.Tree().Resolve("g")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(g.Subgroup().Children()); n != 1 {
		t.Fatalf("initial children: %d", n)
	}

	h.loader.Load([]cordis.EntryOptions{
		{ID: "g", Name: "group", Group: true, Config: "oops"},
	})
	if n := len(g.Subgroup().Children()); n != 1 {
		t.Fatalf("config type error must keep children, got %d", n)
	}
	ce, err := h.loader.Tree().Resolve("g:c")
	if err != nil {
		t.Fatalf("child entry should survive the bad config: %v", err)
	}
	if ce.Fiber() == nil || ce.Fiber().State() != cordis.StateActive {
		t.Fatalf("child should stay active, got %v", ce.Fiber())
	}
}

func TestLoaderEntryIsolate(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	// 域语义：true = 私有域（入口独享，可并存同名服务），
	// 字符串 = 共享域（相同标签的提供者与依赖者互通）。
	h.plugins["provider"] = &cordis.Component{
		Name: "provider",
		Apply: func(ctx *cordis.Context, config any) error {
			_, err := ctx.Provide("svc", config, nil)
			return err
		},
	}
	var seen []any
	newConsumer := func(name string) *cordis.Component {
		return &cordis.Component{
			Name:   name,
			Inject: map[string]any{"svc": nil},
			Apply: func(ctx *cordis.Context, _ any) error {
				v, _ := ctx.Get("svc")
				seen = append(seen, v)
				return nil
			},
		}
	}
	h.plugins["consumer"] = newConsumer("consumer")
	h.plugins["consumer2"] = newConsumer("consumer2")

	// p1/p2 各占私有域：同名服务互不冲突；
	// c1/c2 分别消费共享域 one/two 的服务。
	h.loader.Load([]cordis.EntryOptions{
		{ID: "p1", Name: "provider", Config: 1, Isolate: map[string]any{"svc": "one"}},
		{ID: "p2", Name: "provider", Config: 2, Isolate: map[string]any{"svc": "two"}},
		{ID: "c1", Name: "consumer", Isolate: map[string]any{"svc": "one"}},
		{ID: "c2", Name: "consumer2", Isolate: map[string]any{"svc": "two"}},
	})
	if fmt.Sprint(seen) != fmt.Sprint([]any{1, 2}) {
		t.Fatalf("shared realm routing: %v", seen)
	}

	// 私有域：两个同名提供者并存，互不可见。
	seen = nil
	h.loader.Load([]cordis.EntryOptions{
		{ID: "p1", Name: "provider", Config: 1, Isolate: map[string]any{"svc": true}},
		{ID: "p2", Name: "provider", Config: 2, Isolate: map[string]any{"svc": true}},
		{ID: "c1", Name: "consumer", Isolate: map[string]any{"svc": true}},
	})
	// 消费者私有域 "#c1" 与两个提供者的私有域均不同 → 依赖不满足。
	if len(seen) != 0 {
		t.Fatalf("private realms must not leak: %v", seen)
	}
	e1, _ := h.loader.Tree().Resolve("p1")
	e2, _ := h.loader.Tree().Resolve("p2")
	if e1.Fiber().State() != cordis.StateActive || e2.Fiber().State() != cordis.StateActive {
		t.Fatalf("private-realm providers should coexist: %v %v", e1.Fiber().State(), e2.Fiber().State())
	}
}

// TestLoaderIsolateMigration 域迁移的等价性：**加减 isolate 必须与
// 「注销重建」等效**，无论改动落在提供者一侧还是依赖者一侧。
// 覆盖官方 loader 测试的 relevant / irrelevant 两个方向——
// relevant（改的正是那对服务交换依赖）会断开或恢复连接，
// irrelevant（改的是别的服务名）只触发重载、不影响连接。
func TestLoaderIsolateMigration(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var seen []any
	h.plugins["provider"] = &cordis.Component{
		Name: "provider",
		Apply: func(ctx *cordis.Context, config any) error {
			_, err := ctx.Provide("svc", config, nil)
			return err
		},
	}
	h.plugins["consumer"] = &cordis.Component{
		Name:   "consumer",
		Inject: map[string]any{"svc": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			v, ok := ctx.Get("svc")
			if !ok {
				return fmt.Errorf("consumer: svc unavailable")
			}
			seen = append(seen, v)
			return nil
		},
	}

	stateOf := func(id string) cordis.FiberState {
		t.Helper()
		e, err := h.loader.Tree().Resolve(id)
		if err != nil {
			t.Fatalf("resolve %s: %v", id, err)
		}
		if e.Fiber() == nil {
			return cordis.StateDisposed
		}
		return e.Fiber().State()
	}
	load := func(opts ...cordis.EntryOptions) {
		t.Helper()
		h.loader.Load(opts)
	}

	p := func(iso map[string]any) cordis.EntryOptions {
		return cordis.EntryOptions{ID: "p", Name: "provider", Config: 1, Isolate: iso}
	}
	c := func(iso map[string]any) cordis.EntryOptions {
		return cordis.EntryOptions{ID: "c", Name: "consumer", Isolate: iso}
	}

	// 0) 默认域：直接连通。
	load(p(nil), c(nil))
	if stateOf("c") != cordis.StateActive {
		t.Fatalf("baseline: consumer %v", stateOf("c"))
	}

	// 1) 依赖者侧加 eg isolate（relevant）→ 域不同，断连。
	load(p(nil), c(map[string]any{"svc": "one"}))
	if stateOf("c") != cordis.StatePending {
		t.Fatalf("injector isolate must disconnect: %v", stateOf("c"))
	}

	// 2) 提供者跟进同一域 → 恢复。
	load(p(map[string]any{"svc": "one"}), c(map[string]any{"svc": "one"}))
	if stateOf("c") != cordis.StateActive {
		t.Fatalf("matching realms must reconnect: %v", stateOf("c"))
	}
	if fmt.Sprint(seen) != fmt.Sprint([]any{1, 1}) {
		t.Fatalf("consumer reload sequence: %v", seen)
	}

	// 3) 依赖者撤掉 isolate → 回到默认域，再次断连。
	load(p(map[string]any{"svc": "one"}), c(nil))
	if stateOf("c") != cordis.StatePending {
		t.Fatalf("removing injector isolate must disconnect: %v", stateOf("c"))
	}

	// 4) 提供者也撤掉 → 恢复。
	load(p(nil), c(nil))
	if stateOf("c") != cordis.StateActive {
		t.Fatalf("default realm must reconnect: %v", stateOf("c"))
	}

	// 5) 提供者侧加 isolate（relevant）→ 断连。
	load(p(map[string]any{"svc": "one"}), c(nil))
	if stateOf("c") != cordis.StatePending {
		t.Fatalf("provider isolate must disconnect: %v", stateOf("c"))
	}

	// 6) irrelevant：改的是双方都不依赖的服务名 → 连接不受影响。
	//（双方各自仍会因自身声明变化而重载，这里只断言连接性。）
	load(
		cordis.EntryOptions{ID: "p", Name: "provider", Config: 1, Isolate: map[string]any{"other": "x"}},
		c(map[string]any{"other": "one"}),
	)
	if stateOf("c") != cordis.StateActive {
		t.Fatalf("irrelevant isolate broke the link: %v", stateOf("c"))
	}
	load(
		cordis.EntryOptions{ID: "p", Name: "provider", Config: 1, Isolate: map[string]any{"other": "y"}},
		c(map[string]any{"other": "one"}),
	)
	if stateOf("c") != cordis.StateActive {
		t.Fatalf("irrelevant provider isolate broke the link: %v", stateOf("c"))
	}

	// 7) 共享域引用：两个依赖者共用一个标签，与提供者互通；
	//    移除其中一个不影响另一个（域仍被引用）。
	load(
		p(map[string]any{"svc": "shared"}),
		cordis.EntryOptions{ID: "c", Name: "consumer", Isolate: map[string]any{"svc": "shared"}},
		cordis.EntryOptions{ID: "c2", Name: "consumer", Isolate: map[string]any{"svc": "shared"}},
	)
	if stateOf("c") != cordis.StateActive || stateOf("c2") != cordis.StateActive {
		t.Fatalf("shared realm must serve both consumers: %v %v", stateOf("c"), stateOf("c2"))
	}
	load(
		p(map[string]any{"svc": "shared"}),
		cordis.EntryOptions{ID: "c", Name: "consumer", Isolate: map[string]any{"svc": "shared"}},
	)
	if stateOf("c") != cordis.StateActive {
		t.Fatalf("surviving consumer lost the realm: %v", stateOf("c"))
	}
}

// TestLoaderIsolateTransfer 跨组移动不改变域身份：入口搬到别的分组后，
// 与同标签的提供者仍互为可见（域键由标签决定，与所在分组无关）。
func TestLoaderIsolateTransfer(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var applied []any
	h.plugins["provider"] = &cordis.Component{
		Name: "provider",
		Apply: func(ctx *cordis.Context, config any) error {
			_, err := ctx.Provide("svc", config, nil)
			return err
		},
	}
	h.plugins["consumer"] = &cordis.Component{
		Name:   "consumer",
		Inject: map[string]any{"svc": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			v, _ := ctx.Get("svc")
			applied = append(applied, v)
			return nil
		},
	}

	realm := map[string]any{"svc": "one"}
	h.loader.Load([]cordis.EntryOptions{
		{ID: "p", Name: "provider", Config: 7, Isolate: realm},
		{ID: "g", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "c", Name: "consumer", Isolate: realm},
		}},
	})
	e, _ := h.loader.Tree().Resolve("g:c")
	if e.Fiber() == nil || e.Fiber().State() != cordis.StateActive {
		t.Fatalf("grouped consumer: %v", e.Fiber())
	}
	if fmt.Sprint(applied) != fmt.Sprint([]any{7}) {
		t.Fatalf("grouped consumer saw %v", applied)
	}

	// 移出分组 → 仍在同一 (svc, one) 域，依赖不破。
	if err := h.loader.Update("g:c", cordis.EntryOptions{Name: "consumer", Isolate: realm}, "", -1); err != nil {
		t.Fatal(err)
	}
	e, _ = h.loader.Tree().Resolve("c")
	if e.Fiber() == nil || e.Fiber().State() != cordis.StateActive {
		t.Fatalf("transferred consumer lost its realm: %v", e.Fiber())
	}
	if len(applied) < 2 || applied[len(applied)-1] != 7 {
		t.Fatalf("transferred consumer saw %v", applied)
	}
}

func TestLoaderEntryInject(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var log []string
	h.plugins["db"] = &cordis.Component{
		Name: "db",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("db", "conn", nil)
			return err
		},
	}
	// 插件未声明依赖；入口级 inject 补充声明。
	// Apply 记录 db 可见性（协效应严格性：未声明的服务不可访问）。
	h.plugins["app"] = &cordis.Component{
		Name: "app",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, ok := ctx.Get("db")
			log = append(log, fmt.Sprintf("db=%v", ok))
			return nil
		},
	}

	// db 不存在时先加载 app：依赖未满足，Fiber 停留在 PENDING。
	h.loader.Load([]cordis.EntryOptions{{ID: "a", Name: "app", Inject: map[string]any{"db": nil}}})
	ea, _ := h.loader.Tree().Resolve("a")
	if ea.Fiber() == nil || ea.Fiber().State() != cordis.StatePending {
		t.Fatalf("app should stay pending without db: %v", ea.Fiber())
	}

	// 引入 db → app 自动激活（响应式协效应）。
	h.loader.Load([]cordis.EntryOptions{
		{ID: "d", Name: "db"},
		{ID: "a", Name: "app", Inject: map[string]any{"db": nil}},
	})
	if fmt.Sprint(log) != fmt.Sprint([]string{"db=true"}) {
		t.Fatalf("entry inject activation: %v", log)
	}

	// 入口移除 inject 声明：依赖解除 → 立即重载，
	// 且未声明的服务不再可见（协效应严格性）。
	log = nil
	h.loader.Load([]cordis.EntryOptions{
		{ID: "d", Name: "db"},
		{ID: "a", Name: "app", Inject: map[string]any{}},
	})
	if fmt.Sprint(log) != fmt.Sprint([]string{"db=false"}) {
		t.Fatalf("inject removal: %v", log)
	}
}

func TestLoaderTreeOperations(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["p"] = &cordis.Component{
		Name:  "p",
		Apply: func(ctx *cordis.Context, _ any) error { return nil },
	}

	// Create → 存在且 active。
	e, err := h.loader.Create(cordis.EntryOptions{Name: "p"}, "", -1)
	if err != nil {
		t.Fatal(err)
	}
	id := e.ID()
	if e.Fiber() == nil || e.Fiber().State() != cordis.StateActive {
		t.Fatal("created entry should be active")
	}

	// Update 配置 → fiber 热重载。
	if err := h.loader.Update(id, cordis.EntryOptions{Name: "p", Config: "v"}, "", -1); err != nil {
		t.Fatal(err)
	}
	ee, _ := h.loader.Tree().Resolve(id)
	if ee.Options().Config != "v" {
		t.Fatalf("update config: %v", ee.Options().Config)
	}

	// Remove → 注销。
	if err := h.loader.Remove(id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loader.Tree().Resolve(id); err == nil {
		t.Fatal("entry should be removed")
	}

	// 未知 ID 的错误路径。
	if err := h.loader.Remove("nope"); err == nil {
		t.Fatal("expected error for unknown id")
	}
}

// 回归：跨组移动（EntryTree.Update 的 moved 路径）也必须同步摘下
// 分组子树——否则旧子树残留（子入口永不注销、短 ID 索引与树脱钩，
// 且重建被查重拒绝）。
func TestLoaderGroupMoveRebuild(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var applied int
	h.plugins["leaf"] = &cordis.Component{
		Name: "leaf",
		Apply: func(ctx *cordis.Context, _ any) error {
			applied++
			_, err := ctx.Provide("leaf", applied, nil)
			return err
		},
	}

	child := []cordis.EntryOptions{{ID: "c", Name: "leaf"}}
	h.loader.Load([]cordis.EntryOptions{
		{ID: "outer", Name: "group", Group: true},
		{ID: "inner", Name: "group", Group: true, Config: child},
	})
	if applied != 1 {
		t.Fatalf("initial load: applied=%d", applied)
	}

	// 把 inner 分组整体移入 outer。
	if err := h.loader.Update("inner", cordis.EntryOptions{Name: "group", Group: true, Config: child}, "outer", -1); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loader.Tree().Resolve("outer:inner:c"); err != nil {
		t.Fatalf("moved subtree must be rebuilt under the new parent: %v", err)
	}
	if applied != 2 {
		t.Fatalf("child must be re-instantiated after the move: applied=%d", applied)
	}
	outer, err := h.loader.Tree().Resolve("outer")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(outer.Subgroup().Children()); n != 1 {
		t.Fatalf("outer should hold exactly the moved group: %d", n)
	}
}

// 回归（M-1）：reconcile 的重复短 ID 查重——
// 跨组同名与同列表重复均拒绝（跳过并记日志），store 索引不被覆盖。
func TestLoaderDuplicateShortID(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["leaf"] = &cordis.Component{
		Name:  "leaf",
		Apply: func(*cordis.Context, any) error { return nil },
	}

	// 两个分组各含同名子入口 "web"：后到者被拒，索引仍指向首组。
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g1", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "web", Name: "leaf"},
		}},
		{ID: "g2", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "web", Name: "leaf"},
		}},
	})
	if _, err := h.loader.Tree().Resolve("g1:web"); err != nil {
		t.Fatalf("g1:web should exist: %v", err)
	}
	if _, err := h.loader.Tree().Resolve("g2:web"); err == nil {
		t.Fatal("cross-group duplicate short id must be rejected")
	}
	if _, err := h.loader.Create(cordis.EntryOptions{ID: "web", Name: "leaf"}, "", -1); err == nil {
		t.Fatal("create with existing short id should fail")
	}

	// 同一配置列表内的重复 ID：子入口只实例化一次。
	h.loader.Load([]cordis.EntryOptions{
		{ID: "g1", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "web", Name: "leaf"},
			{ID: "web", Name: "leaf"},
		}},
	})
	g1, err := h.loader.Tree().Resolve("g1")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(g1.Subgroup().Children()); n != 1 {
		t.Fatalf("duplicate ids in one config list must yield a single child: %d", n)
	}
}

// 回归（M-2）：loader 路径的配置校验失败——入口保留 FAILED fiber
// （状态可观测），配置修复后经 Update 原地恢复，不重建实例。
func TestLoaderConfigErrorRecovery(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["strict"] = &cordis.Component{
		Name: "strict",
		Validate: func(config any) (any, error) {
			if s, ok := config.(string); ok {
				return s, nil
			}
			return nil, fmt.Errorf("config must be string")
		},
		Apply: func(*cordis.Context, any) error { return nil },
	}

	h.loader.Load([]cordis.EntryOptions{{ID: "s", Name: "strict", Config: 42}})
	e, _ := h.loader.Tree().Resolve("s")
	if e.Fiber() == nil || e.Fiber().State() != cordis.StateFailed {
		t.Fatalf("invalid config should keep a FAILED fiber on entry: %v", e.Fiber())
	}

	f := e.Fiber()
	h.loader.Load([]cordis.EntryOptions{{ID: "s", Name: "strict", Config: "ok"}})
	if e.Fiber() != f {
		t.Fatal("recovery should reuse the same fiber instance")
	}
	if f.State() != cordis.StateActive {
		t.Fatalf("fixed config should activate fiber: %s", f.State())
	}
}

func TestLoaderCommitHook(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["p"] = &cordis.Component{
		Name:  "p",
		Apply: func(ctx *cordis.Context, _ any) error { return nil },
	}

	h.loader.Load([]cordis.EntryOptions{{ID: "x", Name: "p"}})
	h.loader.Load([]cordis.EntryOptions{{ID: "y", Name: "p"}})
	if len(h.changes) != 3 { // create x、remove x、create y
		t.Fatalf("commit count: %d", len(h.changes))
	}
	if h.changes[0].Options == nil || h.changes[0].Legacy != nil {
		t.Fatalf("first change should be create: %+v", h.changes[0])
	}
	if h.changes[1].Options != nil || h.changes[1].Legacy == nil {
		t.Fatalf("second change should be remove: %+v", h.changes[1])
	}
}

func TestLoaderSelfDispose(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var self *cordis.Fiber
	h.plugins["suicidal"] = &cordis.Component{
		Name: "suicidal",
		Apply: func(ctx *cordis.Context, _ any) error {
			self = ctx.Fiber()
			return nil
		},
	}

	h.loader.Load([]cordis.EntryOptions{{ID: "s", Name: "suicidal"}})
	e, _ := h.loader.Tree().Resolve("s")
	if e.Fiber() == nil {
		t.Fatal("should be loaded")
	}

	// 插件自行卸载。
	h.app.DoSync(func(ctx *cordis.Context) { self.Dispose() })
	h.app.Wait()

	if e.Fiber() != nil {
		t.Fatal("entry fiber should be detached")
	}
	if !e.Disabled() {
		t.Fatal("self-disposed entry should be marked disabled")
	}
	// 最后一次提交记录了禁用变更。
	last := h.changes[len(h.changes)-1]
	if last.Legacy == nil || last.Options == nil || !last.Options.Disabled {
		t.Fatalf("last commit should record disable: %+v", last)
	}
}

// 回归（H-1 的 loader 路径）：单次 Load 协调 1100 个入口——每个
// 入口在同一个调度任务内投递一次 pump，无界队列不得自死锁。
func TestLoaderLargeLoad(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["leaf"] = &cordis.Component{
		Name:  "leaf",
		Apply: func(ctx *cordis.Context, _ any) error { return nil },
	}

	const n = 1100
	opts := make([]cordis.EntryOptions, 0, n)
	for i := 0; i < n; i++ {
		opts = append(opts, cordis.EntryOptions{ID: fmt.Sprintf("e%d", i), Name: "leaf"})
	}

	done := make(chan struct{})
	var (
		loadErr   error
		children  int
		activeCnt int
	)
	go func() {
		defer close(done)
		h.loader.Load(opts)
		children = len(h.loader.Tree().Root().Children())
		for i := 0; i < n; i++ {
			e, err := h.loader.Tree().Resolve(fmt.Sprintf("e%d", i))
			if err != nil {
				loadErr = err
				return
			}
			if e.Fiber() != nil && e.Fiber().State() == cordis.StateActive {
				activeCnt++
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock: 1100-entry Load blocked the scheduler")
	}
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if children != n {
		t.Fatalf("root children: %d, want %d", children, n)
	}
	if activeCnt != n {
		t.Fatalf("active entries: %d, want %d", activeCnt, n)
	}
}

// 上游 validateOptions：ID 不允许含树分隔符，隔离标签必须是
// true 或字符串；入口选项的其余类型由 Go 类型系统保证。
func TestLoaderOptionsValidation(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["leaf"] = &cordis.Component{Name: "leaf", Apply: func(*cordis.Context, any) error { return nil }}

	if _, err := h.loader.Create(cordis.EntryOptions{ID: "a:b", Name: "leaf"}, "", -1); err == nil {
		t.Fatal("expected rejection of an id containing the separator")
	}
	h.loader.Load([]cordis.EntryOptions{
		{ID: "good", Name: "leaf"},
		{ID: "bad-isolate", Name: "leaf", Isolate: map[string]any{"svc": 42}},
	})
	if _, err := h.loader.Tree().Resolve("good"); err != nil {
		t.Fatalf("valid entry rejected: %v", err)
	}
	if _, err := h.loader.Tree().Resolve("bad-isolate"); err == nil {
		t.Fatal("invalid isolate label must be skipped")
	}
}

// 上游 #267：空字符串是一枚合法共享域标签（@），与"未声明隔离"
// 不是一回事。
func TestLoaderEmptyIsolateLabel(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["svc"] = &cordis.Component{
		Name: "svc",
		Apply: func(ctx *cordis.Context, cfg any) error {
			_, err := ctx.Provide("svc", cfg, nil)
			return err
		},
	}
	var seen []string
	h.plugins["consumer"] = &cordis.Component{
		Name:   "consumer",
		Inject: map[string]any{"svc": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			v, _ := ctx.Get("svc")
			seen = append(seen, fmt.Sprint(v))
			return nil
		},
	}

	h.loader.Load([]cordis.EntryOptions{
		{ID: "empty-provider", Name: "svc", Isolate: map[string]any{"svc": ""}, Config: "shared-empty"},
		{ID: "default-provider", Name: "svc", Config: "default-domain"},
		{ID: "empty-consumer", Name: "consumer", Isolate: map[string]any{"svc": ""}},
		{ID: "default-consumer", Name: "consumer"},
	})
	// 空标签消费者应与空标签提供者互通，并与默认域隔离；默认域消费者反之。
	if len(seen) != 2 || seen[0] != "shared-empty" || seen[1] != "default-domain" {
		t.Fatalf("resolved values: %v", seen)
	}
}

// 上游 #271/#370：跨组移动必须同步写回配置源，否则下一次 Load
// 会按旧配置把入口放回原组。
func TestLoaderTransferSurvivesReload(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["leaf"] = &cordis.Component{Name: "leaf", Apply: func(*cordis.Context, any) error { return nil }}
	root := []cordis.EntryOptions{
		{ID: "g1", Name: "group", Group: true, Config: []cordis.EntryOptions{{ID: "c", Name: "leaf", Config: "v1"}}},
		{ID: "g2", Name: "group", Group: true},
	}
	h.loader.Load(root)

	if err := h.loader.Update("g1:c", cordis.EntryOptions{ID: "c", Name: "leaf", Config: "v1"}, "g2", -1); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loader.Tree().Resolve("g1:c"); err == nil {
		t.Fatal("entry still under source group after move")
	}
	if _, err := h.loader.Tree().Resolve("g2:c"); err != nil {
		t.Fatalf("entry missing under target group: %v", err)
	}

	// 原始根配置（切片元素）应已被写回：再次 Load 不回滚。
	h.loader.Load(root)
	if _, err := h.loader.Tree().Resolve("g2:c"); err != nil {
		t.Fatalf("move was reverted by reload: %v", err)
	}
}

// 上游 Entry.update 的部分 options 语义：未给出的字段保留原值。
func TestLoaderPatchKeepsOtherFields(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	var got string
	h.plugins["leaf"] = &cordis.Component{
		Name: "leaf",
		Apply: func(_ *cordis.Context, cfg any) error {
			got = fmt.Sprint(cfg)
			return nil
		},
	}
	h.loader.Load([]cordis.EntryOptions{{ID: "a", Name: "leaf", Config: "v1", Disabled: false}})
	if got != "v1" {
		t.Fatalf("initial config: %q", got)
	}

	var config any = "v2"
	if err := h.loader.Patch("a", cordis.EntryPatch{Config: &config}); err != nil {
		t.Fatal(err)
	}
	if got != "v2" {
		t.Fatalf("patched config: %q", got)
	}
	e, err := h.loader.Tree().Resolve("a")
	if err != nil {
		t.Fatal(err)
	}
	if e.Options().Name != "leaf" {
		t.Fatalf("name lost by patch: %q", e.Options().Name)
	}
}

// 上游 spec.state / spec.path() / ctx.spec 的 Go 化：入口暴露状态与
// 祖先链，并把最近的入口作为 "spec" 虚拟服务提供给自己和后代。
func TestLoaderEntryStatePathAndSpecService(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["leaf"] = &cordis.Component{
		Name:  "leaf",
		Apply: func(*cordis.Context, any) error { return nil },
	}
	h.loader.Load([]cordis.EntryOptions{{
		ID: "g", Name: "group", Group: true, Config: []cordis.EntryOptions{
			{ID: "c", Name: "leaf"},
		},
	}})

	leaf, err := h.loader.Tree().Resolve("g:c")
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := leaf.State(); !ok || st != cordis.StateActive {
		t.Fatalf("entry state: %v, %v", st, ok)
	}
	path := leaf.Path()
	if len(path) != 2 || path[0].Options().ID != "g" || path[1] != leaf {
		t.Fatalf("entry path: %v", path)
	}
	ctx := leaf.Context()
	if ctx == nil || ctx.Spec() != leaf {
		t.Fatalf("spec service view: %v", ctx)
	}
	if got, ok := ctx.Get("spec"); !ok || got != leaf {
		t.Fatalf("ctx.Get(spec): %v, %v", got, ok)
	}
	group, err := h.loader.Tree().Resolve("g")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := group.State(); ok {
		t.Fatal("group entry must not expose a business fiber state")
	}

	disabled := true
	if err := h.loader.Patch("g:c", cordis.EntryPatch{Disabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, ok := leaf.State(); ok {
		t.Fatal("disabled entry must report no running state")
	}
}

// 上游 SpecRuntime 的关键顺序：隔离先于配置求值，且求值发生在
// 实例的上下文中（能看到已解析的依赖与 spec）。Go 侧用
// Component.Config 表达，每次加载/重载都在 Validate 之前执行。
func TestLoaderConfigEvaluatedInEntryContext(t *testing.T) {
	h := newLoaderHarness(t)
	defer h.close()

	h.plugins["svc"] = &cordis.Component{
		Name: "svc",
		Apply: func(ctx *cordis.Context, config any) error {
			_, err := ctx.Provide("db", config, nil)
			return err
		},
	}
	var evaluated []string
	var applied string
	h.plugins["cfg"] = &cordis.Component{
		Name: "cfg",
		Config: func(ctx *cordis.Context, config any) (any, error) {
			entry := ctx.Spec()
			if entry == nil {
				return nil, fmt.Errorf("missing spec service")
			}
			if got, ok := ctx.Get("spec"); !ok || got != entry {
				return nil, fmt.Errorf("spec service mismatch: %v", got)
			}
			db, ok := ctx.Get("db")
			if !ok {
				return nil, fmt.Errorf("db not resolved during config evaluation")
			}
			evaluated = append(evaluated, fmt.Sprint(db))
			return fmt.Sprintf("%v/%v", config, db), nil
		},
		Apply: func(_ *cordis.Context, config any) error {
			applied = fmt.Sprint(config)
			return nil
		},
	}

	h.loader.Load([]cordis.EntryOptions{
		{ID: "db-a", Name: "svc", Config: "A", Isolate: map[string]any{"db": "@a"}},
		{ID: "db-b", Name: "svc", Config: "B", Isolate: map[string]any{"db": "@b"}},
		{ID: "c", Name: "cfg", Config: "x", Inject: map[string]any{"db": nil}, Isolate: map[string]any{"db": "@a"}},
	})
	if applied != "x/A" || fmt.Sprint(evaluated) != fmt.Sprint([]string{"A"}) {
		t.Fatalf("config evaluation: applied=%q evaluated=%v", applied, evaluated)
	}

	isolate := map[string]any{"db": "@b"}
	if err := h.loader.Patch("c", cordis.EntryPatch{Isolate: &isolate}); err != nil {
		t.Fatal(err)
	}
	if applied != "x/B" || fmt.Sprint(evaluated) != fmt.Sprint([]string{"A", "B"}) {
		t.Fatalf("config re-evaluation after isolate: applied=%q evaluated=%v", applied, evaluated)
	}
}

// BenchmarkLoaderLoad 度量声明式协调的吞吐：每个入口一次
// 实例化 + 索引登记（H-1 修复后不再受固定队列容量限制）。
func BenchmarkLoaderLoad(b *testing.B) {
	b.Run("load-100", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			h := &loaderHarness{app: cordis.New(), plugins: map[string]*cordis.Component{}}
			h.loader = cordis.NewLoader(h.app, func(string) (*cordis.Component, error) {
				return &cordis.Component{Name: "leaf", Apply: func(*cordis.Context, any) error { return nil }}, nil
			})
			opts := make([]cordis.EntryOptions, 0, 100)
			for j := 0; j < 100; j++ {
				opts = append(opts, cordis.EntryOptions{ID: fmt.Sprintf("e%d", j), Name: "leaf"})
			}
			h.loader.Load(opts)
			h.app.Close()
		}
	})
}
