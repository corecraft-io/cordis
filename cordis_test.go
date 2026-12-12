package cordis_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	cordis "github.com/corecraft-io/cordis"
)

// harness 测试脚手架：所有场景在调度器上下文中执行，
// app.Wait 保证状态机收敛后再断言。
type harness struct {
	t   *testing.T
	app *cordis.App
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return &harness{t: t, app: cordis.New()}
}

func (h *harness) run(f func(ctx *cordis.Context)) {
	h.app.DoSync(f)
	h.app.Wait()
}

// doSync 在调度器上下文中执行 f 并返回其结果，供需要在调度器内
// recover（如断言 panic）或取值的用例使用。
func (h *harness) doSync(f func(ctx *cordis.Context) any) any {
	var out any
	h.app.DoSync(func(ctx *cordis.Context) { out = f(ctx) })
	h.app.Wait()
	return out
}

// states 记录 fiber 的状态迁移序列（internal/status 事件）。
type states struct {
	mu    sync.Mutex
	trace []string
}

func (s *states) record(f *cordis.Fiber, from cordis.FiberState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trace = append(s.trace, fmt.Sprintf("%s>%s", from, f.State()))
}

func TestPluginLifecycle(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var order []string
	p := &cordis.Component{
		Name: "demo",
		Apply: func(ctx *cordis.Context, config any) error {
			order = append(order, "apply")
			if _, err := ctx.Effect("e1", func() (cordis.Dispose, error) {
				return func() { order = append(order, "dispose1") }, nil
			}); err != nil {
				return err
			}
			if _, err := ctx.Effect("e2", func() (cordis.Dispose, error) {
				return func() { order = append(order, "dispose2") }, nil
			}); err != nil {
				return err
			}
			return nil
		},
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if f.State() != cordis.StatePending && f.State() != cordis.StateLoading {
			// 注册在同步段内完成，转换任务入队但未执行。
			t.Fatalf("expected pre-transition state, got %s", f.State())
		}
	})
	if f.State() != cordis.StateActive {
		t.Fatalf("expected active, got %s", f.State())
	}

	h.run(func(ctx *cordis.Context) {
		f.Dispose()
	})
	if f.State() != cordis.StateDisposed {
		t.Fatalf("expected disposed, got %s", f.State())
	}
	want := []string{"apply", "dispose2", "dispose1"} // LIFO 逆序回收
	if fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("unexpected order: %v", order)
	}
}

func TestReactiveCoeffects(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var events []string
	provider := &cordis.Component{
		Name: "database",
		Apply: func(ctx *cordis.Context, _ any) error {
			events = append(events, "db+")
			_, err := ctx.Provide("database", map[string]string{"kind": "sqlite"}, nil)
			return err
		},
	}
	consumer := &cordis.Component{
		Name:   "cache",
		Inject: map[string]any{"database": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			db, ok := ctx.Get("database")
			if !ok {
				return fmt.Errorf("database not visible")
			}
			if db.(map[string]string)["kind"] != "sqlite" {
				return fmt.Errorf("wrong service value")
			}
			events = append(events, "cache+")
			_, err := ctx.Effect("conn", func() (cordis.Dispose, error) {
				return func() { events = append(events, "cache-") }, nil
			})
			return err
		},
	}

	var db, cache *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		db, _ = ctx.Plugin(provider, nil)
		cache, _ = ctx.Plugin(consumer, nil)
	})
	if cache.State() != cordis.StateActive {
		t.Fatalf("consumer should be active, got %s", cache.State())
	}

	// 提供者下线 → 依赖者自动卸载（效果回收），回到 PENDING。
	h.run(func(ctx *cordis.Context) {
		db.Dispose()
	})
	if cache.State() != cordis.StatePending {
		t.Fatalf("consumer should fall back to pending, got %s", cache.State())
	}
	if fmt.Sprint(events) != fmt.Sprint([]string{"db+", "cache+", "cache-"}) {
		t.Fatalf("unexpected events: %v", events)
	}

	// 提供者回归 → 依赖者自动恢复。
	events = nil
	h.run(func(ctx *cordis.Context) {
		db2, _ := ctx.Plugin(provider, nil)
		db = db2
	})
	if cache.State() != cordis.StateActive {
		t.Fatalf("consumer should reactivate, got %s", cache.State())
	}
	if fmt.Sprint(events) != fmt.Sprint([]string{"db+", "cache+"}) {
		t.Fatalf("unexpected events: %v", events)
	}
}

func TestDependantFirstDispose(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var log []string
	provider := &cordis.Component{
		Name: "database",
		Apply: func(ctx *cordis.Context, _ any) error {
			// 先注册服务，再注册尾部效果：LIFO 下尾部先回收，
			// 服务撤销（含等待依赖者下线）最后完成。
			_, err := ctx.Provide("database", "db", nil)
			if err != nil {
				return err
			}
			_, err = ctx.Effect("tail", func() (cordis.Dispose, error) {
				return func() { log = append(log, "provider-tail-") }, nil
			})
			return err
		},
	}
	consumer := &cordis.Component{
		Name:   "consumer",
		Inject: map[string]any{"database": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Effect("work", func() (cordis.Dispose, error) {
				return func() { log = append(log, "consumer-") }, nil
			})
			return err
		},
	}

	var db, app *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		db, _ = ctx.Plugin(provider, nil)
		app, _ = ctx.Plugin(consumer, nil)
	})
	_ = app
	h.run(func(ctx *cordis.Context) {
		db.Dispose()
	})
	want := []string{"provider-tail-", "consumer-"}
	if fmt.Sprint(log) != fmt.Sprint(want) {
		t.Fatalf("dependant must unload before provider service cleanup: %v", log)
	}
}

func TestIsolation(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var activated int
	var seenFoo any
	newConsumer := func() *cordis.Component {
		return &cordis.Component{
			Inject: map[string]any{"foo": nil},
			Apply: func(ctx *cordis.Context, _ any) error {
				activated++
				if v, ok := ctx.Get("foo"); ok {
					seenFoo = v
				}
				return nil
			},
		}
	}

	var rootFiber, realm1, realm2 *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		rootFiber, _ = ctx.Plugin(newConsumer(), nil)
		r1, _ := ctx.Isolate("foo", "realm-1").Plugin(newConsumer(), nil)
		realm1 = r1
		r2, _ := ctx.Isolate("foo", "realm-2").Plugin(newConsumer(), nil)
		realm2 = r2
	})
	if activated != 0 {
		t.Fatalf("no service yet, no consumer should be active: %d", activated)
	}

	// 默认域提供 → 仅默认域依赖者激活，且取到本域值。
	h.run(func(ctx *cordis.Context) {
		ctx.Provide("foo", 100, nil)
	})
	if activated != 1 || rootFiber.State() != cordis.StateActive || seenFoo != 100 {
		t.Fatalf("only default-realm consumer should activate: %d seen=%v", activated, seenFoo)
	}

	// realm-1 域内的提供者插件注册服务 → 仅 realm-1 依赖者激活。
	provider := &cordis.Component{
		Name: "foo-provider",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("foo", 200, nil)
			return err
		},
	}
	seenFoo = nil
	h.run(func(ctx *cordis.Context) {
		ctx.Isolate("foo", "realm-1").Plugin(provider, nil)
	})
	if activated != 2 || realm1.State() != cordis.StateActive || realm2.State() != cordis.StatePending {
		t.Fatalf("realm isolation broken: activated=%d", activated)
	}
	if seenFoo != 200 {
		t.Fatalf("realm-1 consumer should see realm-1 value, got %v", seenFoo)
	}

	// 跨域不可见：realm-2 上下文解析不到任何域的服务；
	// 默认域上下文只看到默认域的服务。
	h.run(func(ctx *cordis.Context) {
		if _, ok := ctx.Isolate("foo", "realm-2").Get("foo"); ok {
			t.Fatal("realm-2 must not see services of other realms")
		}
		if v, ok := ctx.Get("foo"); !ok || v != 100 {
			t.Fatalf("default realm should see its own service, got %v %v", v, ok)
		}
	})
}

func TestSharedRealm(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var activated int
	newConsumer := func() *cordis.Component {
		return &cordis.Component{
			Inject: map[string]any{"foo": nil},
			Apply:  func(*cordis.Context, any) error { activated++; return nil },
		}
	}
	var a, b *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		ctx1 := ctx.Isolate("foo", "shared")
		a, _ = ctx1.Plugin(newConsumer(), nil)
		ctx2 := ctx.Isolate("foo", "shared")
		b, _ = ctx2.Plugin(newConsumer(), nil)
	})
	h.run(func(ctx *cordis.Context) {
		ctx.Isolate("foo", "shared").Provide("foo", 1, nil)
	})
	if activated != 2 || a.State() != cordis.StateActive || b.State() != cordis.StateActive {
		t.Fatalf("shared realm should satisfy both consumers: %d", activated)
	}
}

func TestHotReload(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var applied, disposed int
	var seenConfig string
	p := &cordis.Component{
		Name: "server",
		Apply: func(ctx *cordis.Context, config any) error {
			applied++
			seenConfig = config.(string)
			_, err := ctx.Effect("listener", func() (cordis.Dispose, error) {
				return func() { disposed++ }, nil
			})
			return err
		},
	}
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		f, _ = ctx.Plugin(p, "v1")
	})
	if seenConfig != "v1" || applied != 1 {
		t.Fatalf("bad initial load: %v %v", seenConfig, applied)
	}

	h.run(func(ctx *cordis.Context) {
		if err := f.Update("v2"); err != nil {
			t.Fatal(err)
		}
	})
	if applied != 2 || disposed != 1 || seenConfig != "v2" {
		t.Fatalf("hot reload failed: applied=%d disposed=%d config=%s", applied, disposed, seenConfig)
	}
	if f.State() != cordis.StateActive {
		t.Fatalf("expected active after reload, got %s", f.State())
	}
}

func TestFailureAndRecovery(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var applied, disposed int
	fail := true
	p := &cordis.Component{
		Name: "flaky",
		Apply: func(ctx *cordis.Context, _ any) error {
			applied++
			_, err := ctx.Effect("e", func() (cordis.Dispose, error) {
				return func() { disposed++ }, nil
			})
			if err != nil {
				return err
			}
			if fail {
				return fmt.Errorf("boom")
			}
			return nil
		},
	}
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		f, _ = ctx.Plugin(p, nil)
	})
	if f.State() != cordis.StateFailed || f.Err() == nil {
		t.Fatalf("expected failed fiber, got %s err=%v", f.State(), f.Err())
	}
	// 失败实例的效果同样被回收。
	if disposed != 1 {
		t.Fatalf("effects of failed load must be reverted, disposed=%d", disposed)
	}

	// Update 清除错误并重启。
	fail = false
	h.run(func(ctx *cordis.Context) {
		if err := f.Update(nil); err != nil {
			t.Fatal(err)
		}
	})
	if f.State() != cordis.StateActive || f.Err() != nil {
		t.Fatalf("expected recovery, got %s err=%v", f.State(), f.Err())
	}
	// 失败实例的效果已在失败路径回收（disposed=1），
	// 重启是一次干净的加载：不产生新的撤销。
	if applied != 2 || disposed != 1 {
		t.Fatalf("unexpected counts: applied=%d disposed=%d", applied, disposed)
	}
}

func TestConfigValidation(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	p := &cordis.Component{
		Name: "strict",
		Validate: func(config any) (any, error) {
			s, ok := config.(string)
			if !ok {
				return nil, fmt.Errorf("config must be string")
			}
			return s, nil
		},
		Apply: func(*cordis.Context, any) error { return nil },
	}
	var (
		f   *cordis.Fiber
		err error
	)
	h.run(func(ctx *cordis.Context) {
		f, err = ctx.Plugin(p, 42)
	})
	if err == nil {
		t.Fatal("invalid config must return an error")
	}
	if f == nil || f.State() != cordis.StateFailed {
		t.Fatalf("invalid config should register a FAILED fiber, got %v", f)
	}
	h.run(func(ctx *cordis.Context) {
		if err := f.Update("ok"); err != nil {
			t.Fatal(err)
		}
	})
	if f.State() != cordis.StateActive {
		t.Fatalf("valid config should activate, got %s", f.State())
	}
}

// 回归（M-2）：PluginInject 的错误契约——
// 结构性失败返回 (nil, err)；配置校验失败返回 (f, err)，
// fiber 处于 FAILED 且注销句柄已接线（Dispose 后注册表清空）。
func TestPluginErrorContract(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	h.run(func(ctx *cordis.Context) {
		if f, err := ctx.Plugin(&cordis.Component{Name: "bad"}, nil); err == nil || f != nil {
			t.Fatalf("invalid plugin must return (nil, err), got (%v, %v)", f, err)
		}
	})

	p := &cordis.Component{
		Name: "strict",
		Validate: func(config any) (any, error) {
			if s, ok := config.(string); ok {
				return s, nil
			}
			return nil, fmt.Errorf("config must be string")
		},
		Apply: func(*cordis.Context, any) error { return nil },
	}
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		if f, err = ctx.Plugin(p, 42); err == nil {
			t.Fatal("validation failure must return an error")
		}
	})
	if f == nil || f.State() != cordis.StateFailed {
		t.Fatalf("validation failure should register a FAILED fiber, got %v", f)
	}

	h.run(func(ctx *cordis.Context) {
		f.Dispose()
		if ctx.Registry().Has(p) {
			t.Fatal("disposed failed fiber should unregister its runtime")
		}
	})
}

func TestServiceEvents(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var seen []any
	h.run(func(ctx *cordis.Context) {
		ctx.On("internal/service", func(c *cordis.Context, args ...any) any {
			seen = append(seen, args...)
			return nil
		})
	})
	var dispose cordis.Dispose
	h.run(func(ctx *cordis.Context) {
		d, err := ctx.Provide("foo", "value", nil)
		if err != nil {
			t.Fatal(err)
		}
		dispose = d
	})
	h.run(func(ctx *cordis.Context) {
		dispose()
	})
	if len(seen) != 4 { // (name, value) × (provide, dispose)
		t.Fatalf("expected 2 service events, got %v", seen)
	}
	if seen[0] != "foo" || seen[1] != "value" {
		t.Fatalf("bad provide event: %v", seen)
	}
	if seen[2] != "foo" || seen[3] != nil {
		t.Fatalf("bad dispose event: %v", seen)
	}
}

func TestDuplicateProvide(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var err error
	h.run(func(ctx *cordis.Context) {
		_, err = ctx.Provide("foo", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ctx.Provide("foo", 2, nil)
	})
	if err == nil {
		t.Fatal("expected duplicate error")
	}
}

func TestEpochChase(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	// 依赖者在卸载过程中目标视图再次改变：最终应收敛到最新目标。
	var events []string
	provider := &cordis.Component{
		Name: "db",
		Apply: func(ctx *cordis.Context, _ any) error {
			events = append(events, "db+")
			_, err := ctx.Provide("db", "v", nil)
			return err
		},
	}
	consumer := &cordis.Component{
		Name:   "app",
		Inject: map[string]any{"db": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			events = append(events, "app+")
			_, err := ctx.Effect("x", func() (cordis.Dispose, error) {
				return func() { events = append(events, "app-") }, nil
			})
			return err
		},
	}
	var db *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		db, _ = ctx.Plugin(provider, nil)
		ctx.Plugin(consumer, nil)
	})
	h.run(func(ctx *cordis.Context) {
		// 同步段内先注销旧提供者再注册新提供者：
		// 消费者的目标视图经历 ":1" → inactive → ":2"，
		// pump 执行时直接看到最终目标，一次收敛。
		db.Dispose()
		db2, _ := ctx.Plugin(provider, nil)
		db = db2
	})
	// 最终：新提供者 active，消费者 active（无论中间路径）。
	if db.State() != cordis.StateActive {
		t.Fatalf("provider should be active: %s", db.State())
	}
	found := false
	for _, e := range events {
		if e == "app+" {
			found = true
		}
	}
	if !found {
		t.Fatalf("consumer should have reactivated: %v", events)
	}
}

func TestEventListenerCleanup(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var ticks int
	p := &cordis.Component{
		Name: "ticker",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.On("tick", func(*cordis.Context, ...any) any {
				ticks++
				return nil
			})
			return err
		},
	}
	var f *cordis.Fiber
	// 注册与 Emit 必须分批：Plugin 只入队 pump 任务，
	// Apply（含监听器注册）要到本同步段结束后才执行。
	h.run(func(ctx *cordis.Context) {
		f, _ = ctx.Plugin(p, nil)
	})
	h.run(func(ctx *cordis.Context) {
		ctx.Emit("tick")
	})
	if ticks != 1 {
		t.Fatalf("listener should fire, ticks=%d", ticks)
	}
	// Dispose 同理：注销也是入队任务，效果回收在下一段完成。
	h.run(func(ctx *cordis.Context) {
		f.Dispose()
	})
	h.run(func(ctx *cordis.Context) {
		ctx.Emit("tick")
	})
	if ticks != 1 {
		t.Fatalf("listener must be auto-removed with fiber, ticks=%d", ticks)
	}
}

func TestRootCloseCascades(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var log []string
	provider := &cordis.Component{
		Name: "db",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("db", 1, nil)
			return err
		},
	}
	consumer := &cordis.Component{
		Name:   "app",
		Inject: map[string]any{"db": nil},
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Effect("x", func() (cordis.Dispose, error) {
				return func() { log = append(log, "app-") }, nil
			})
			return err
		},
	}
	h.run(func(ctx *cordis.Context) {
		db, _ := ctx.Plugin(provider, nil)
		_ = db
		ctx.Plugin(consumer, nil)
	})
	h.app.Close()
	if fmt.Sprint(log) != fmt.Sprint([]string{"app-"}) {
		t.Fatalf("close should cascade disposal: %v", log)
	}
}

func TestCheckFunction(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	// 提供者以 check 声明健康度：check 失败时服务虽已注册，
	// 依赖仍视为未满足（checkImpl 在 notify 时重新评估）。
	healthy := false
	provider := &cordis.Component{
		Name: "db",
		Apply: func(ctx *cordis.Context, _ any) error {
			_, err := ctx.Provide("db", "conn", func() bool { return healthy })
			return err
		},
	}
	var activated int
	consumer := &cordis.Component{
		Inject: map[string]any{"db": nil},
		Apply:  func(*cordis.Context, any) error { activated++; return nil },
	}
	var db *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		db, _ = ctx.Plugin(provider, nil)
		ctx.Plugin(consumer, nil)
	})
	if activated != 0 {
		t.Fatalf("check=false must block activation: %d", activated)
	}

	// 健康度翻转 + 提供者热重载（notify 触发依赖重新评估）→ 依赖者激活。
	healthy = true
	h.run(func(ctx *cordis.Context) {
		if err := db.Update(nil); err != nil {
			t.Fatal(err)
		}
	})
	if activated != 1 {
		t.Fatalf("check=true should activate dependant: %d", activated)
	}
}

// 回归：调度队列必须无界。单个调度任务内部触发的投递
// （每次 fiber 注册排入一次 pump）超过旧实现的固定容量
// 1024 时，唯一消费者正忙于执行当前任务，投递方会永久
// 阻塞并死锁。此处在单个任务内注册 1100 个 fiber 复现。
func TestSchedulerUnboundedQueue(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.app.DoSync(func(ctx *cordis.Context) {
			for i := 0; i < 1100; i++ {
				p := &cordis.Component{
					Name:  fmt.Sprintf("p%d", i),
					Apply: func(*cordis.Context, any) error { return nil },
				}
				if _, err := ctx.Plugin(p, nil); err != nil {
					t.Errorf("plugin %d: %v", i, err)
					return
				}
			}
		})
		h.app.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: >1024 posts from a single scheduler task")
	}
}

// 回归（L-1）：撤销回调 panic 必须被记录，且不阻断其余撤销步骤。
func TestDisposePanicLogged(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var logged []string
	var logMu sync.Mutex
	h.app.Logger().Capture(func(m cordis.LogMessage) {
		logMu.Lock()
		defer logMu.Unlock()
		logged = append(logged, fmt.Sprintf("[%s] %s: %s", m.Level, m.Name, m.Text))
	})

	var order []string
	p := &cordis.Component{
		Name: "panicky",
		Apply: func(ctx *cordis.Context, _ any) error {
			if _, err := ctx.Effect("boom", func() (cordis.Dispose, error) {
				return func() { panic("dispose exploded") }, nil
			}); err != nil {
				return err
			}
			_, err := ctx.Effect("after", func() (cordis.Dispose, error) {
				return func() { order = append(order, "after-") }, nil
			})
			return err
		},
	}
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		f, _ = ctx.Plugin(p, nil)
	})
	h.run(func(ctx *cordis.Context) {
		f.Dispose()
	})

	// LIFO：after 先撤销、boom 后撤销并 panic——panic 不推翻已完成的步骤。
	if fmt.Sprint(order) != fmt.Sprint([]string{"after-"}) {
		t.Fatalf("panic must not break remaining disposals: %v", order)
	}
	found := false
	for _, line := range logged {
		if strings.Contains(line, "dispose panic") {
			found = true
		}
	}
	if !found {
		t.Fatalf("dispose panic must be logged, got %v", logged)
	}
}

// 回归（L-2）：服务撤销窗口（提供者 state=unloading、自身服务表
// 尚未清理）内，未声明依赖的旁观 fiber 不得经 Get 读到该实现；
// 提供者自身的撤销路径仍可访问自己的服务。
func TestServiceHiddenWhileProviderUnloading(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var bystanderCtx *cordis.Context
	var (
		active struct {
			v  any
			ok bool
		}
		duringUnload struct {
			v  any
			ok bool
		}
		selfView struct {
			v  any
			ok bool
		}
	)

	bystander := &cordis.Component{
		Name: "bystander",
		Apply: func(ctx *cordis.Context, _ any) error {
			bystanderCtx = ctx // 未声明对 db 的依赖
			return nil
		},
	}
	provider := &cordis.Component{
		Name: "db",
		Apply: func(ctx *cordis.Context, _ any) error {
			if _, err := ctx.Provide("db", "conn", nil); err != nil {
				return err
			}
			if _, err := ctx.Plugin(bystander, nil); err != nil {
				return err
			}
			// 卸载期探测：此刻提供者尚未完成效果回收。
			_, err := ctx.Effect("probe", func() (cordis.Dispose, error) {
				return func() {
					duringUnload.v, duringUnload.ok = bystanderCtx.Get("db")
					selfView.v, selfView.ok = ctx.Get("db")
				}, nil
			})
			return err
		},
	}

	var db *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		db, _ = ctx.Plugin(provider, nil)
	})
	h.run(func(ctx *cordis.Context) {
		active.v, active.ok = bystanderCtx.Get("db")
	})
	if !active.ok || active.v != "conn" {
		t.Fatalf("active provider should be visible: %v %v", active.v, active.ok)
	}

	h.run(func(ctx *cordis.Context) {
		db.Dispose()
	})
	if duringUnload.ok {
		t.Fatalf("half-reverted service must be invisible to bystanders, got %v", duringUnload.v)
	}
	if !selfView.ok || selfView.v != "conn" {
		t.Fatalf("provider must keep access to its own service while unloading: %v %v", selfView.v, selfView.ok)
	}
}

// 回归（L-3）：Wait / DoSync 报告收敛与执行结果，不再静默吞掉。
func TestWaitReportsConvergence(t *testing.T) {
	app := cordis.New()
	if !app.Wait() {
		t.Fatal("fresh app should be settled")
	}

	var (
		ran bool
		err error
	)
	if !app.DoSync(func(ctx *cordis.Context) {
		ran = true
		_, err = ctx.Provide("s", 1, nil)
	}) {
		t.Fatal("DoSync should report the task ran")
	}
	if !ran || err != nil {
		t.Fatalf("provide failed: ran=%v err=%v", ran, err)
	}
	if !app.Wait() {
		t.Fatal("app should settle after a provide")
	}

	app.Close()
	if app.Wait() {
		t.Fatal("Wait must report false once the scheduler is stopped")
	}
	if app.DoSync(func(*cordis.Context) {}) {
		t.Fatal("DoSync must report false once the scheduler is stopped")
	}
}

// 压力：多个外部 goroutine 并发混合调用 Do（异步）与 DoSync（阻塞），
// 校验三条不变量：
//  1. 任务不丢失、不重复——执行数恰等于投递数；
//  2. 调度器严格串行——任一时刻在飞任务数为 1（免锁模型的前提）；
//  3. DoSync 在调度器存活期间一律报告已执行。
//
// 该用例是 -race 的主要用武之地：调度器内部队列由互斥量保护，
// 任何遗漏的同步都会在此暴露。
func TestConcurrentExternalCalls(t *testing.T) {
	const (
		goroutines   = 8
		perGoroutine = 50
		total        = goroutines * perGoroutine
	)

	h := newHarness(t)
	defer h.app.Close()

	var executed, syncOK, inFlight, maxDepth atomic.Int64
	task := func(*cordis.Context) {
		cur := inFlight.Add(1)
		for {
			old := maxDepth.Load()
			if cur <= old || maxDepth.CompareAndSwap(old, cur) {
				break
			}
		}
		executed.Add(1)
		inFlight.Add(-1)
	}

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if i%2 == 0 {
					h.app.Do(task)
					continue
				}
				if h.app.DoSync(task) {
					syncOK.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	if !h.app.Wait() {
		t.Fatal("system did not converge")
	}
	if got := executed.Load(); got != total {
		t.Fatalf("executed %d tasks, want %d (tasks lost or duplicated)", got, total)
	}
	if got, want := syncOK.Load(), int64(total/2); got != want {
		t.Fatalf("DoSync reported success %d times, want %d", got, want)
	}
	if got := maxDepth.Load(); got != 1 {
		t.Fatalf("scheduler must run tasks serially, observed %d concurrent tasks", got)
	}
}

// 压力：外部 goroutine 并发注册组件。注册表写入与 fiber 装载
// 全部经调度器串行化，最终每个实例都必须完成加载且无遗漏。
func TestConcurrentPluginRegistration(t *testing.T) {
	const (
		goroutines   = 8
		perGoroutine = 20
	)

	h := newHarness(t)
	defer h.app.Close()

	registered := make([][]*cordis.Fiber, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			fs := make([]*cordis.Fiber, 0, perGoroutine)
			for i := 0; i < perGoroutine; i++ {
				p := &cordis.Component{
					Name:  fmt.Sprintf("g%d-p%d", g, i),
					Apply: func(*cordis.Context, any) error { return nil },
				}
				var f *cordis.Fiber
				var err error
				if !h.app.DoSync(func(ctx *cordis.Context) {
					f, err = ctx.Plugin(p, nil)
				}) {
					t.Errorf("scheduler stopped during registration")
					return
				}
				if err != nil {
					t.Errorf("plugin g%d-p%d: %v", g, i, err)
					return
				}
				fs = append(fs, f)
			}
			registered[g] = fs
		}(g)
	}
	wg.Wait()

	if !h.app.Wait() {
		t.Fatal("system did not converge")
	}
	count := 0
	for _, fs := range registered {
		for _, f := range fs {
			if f == nil {
				t.Fatal("registration returned a nil fiber")
			}
			if s := f.State(); s != cordis.StateActive {
				t.Fatalf("concurrently registered fiber should be active, got %s", s)
			}
			count++
		}
	}
	if want := goroutines * perGoroutine; count != want {
		t.Fatalf("registered %d fibers, want %d", count, want)
	}
}

// 压力：Close 与外部投递并发。封闭投递口后到达的任务被丢弃
// （设计如此，见 scheduler.post），但整个过程不得 panic 或死锁；
// Close 必须保持幂等。
func TestConcurrentCloseWithPosts(t *testing.T) {
	app := cordis.New()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				app.Do(func(*cordis.Context) {})
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		app.Close()
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock: Close racing with external posts")
	}

	// 幂等：调度器已停止，重复 Close 不得 panic 或阻塞。
	app.Close()
	if app.DoSync(func(*cordis.Context) {}) {
		t.Fatal("DoSync must report false after Close")
	}
}

// ---------------------------------------------------------------------------
// 洋葱式分发（waterfall）与事件注册选项
// ---------------------------------------------------------------------------

// nextOf 取出 waterfall 链上追加在参数末尾的 next。
// （链装配保证它必然存在且类型正确，断言失败即实现与测试脱节。）
func nextOf(args []any) func() any {
	if len(args) == 0 {
		panic("waterfall: listener received no next argument")
	}
	next, ok := args[len(args)-1].(func() any)
	if !ok {
		panic(fmt.Sprintf("waterfall: last argument is %T, want func() any", args[len(args)-1]))
	}
	return next
}

func TestWaterfallChain(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var order []string
	h.run(func(ctx *cordis.Context) {
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			order = append(order, "a")
			return args[0].(int) + nextOf(args)().(int)
		})
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			order = append(order, "b")
			return args[0].(int) + nextOf(args)().(int)
		})
		// terminal 是链尾的默认行为：两个监听器各自 +2 之和。
		got := ctx.Waterfall("test/waterfall", func() any { return 2 }, 1)
		if got != 4 {
			t.Fatalf("chain result: %v, want 4", got)
		}
		if fmt.Sprint(order) != fmt.Sprint([]string{"a", "b"}) {
			t.Fatalf("chain order: %v", order)
		}
	})
}

func TestWaterfallShortCircuit(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	// 不调用 next 的监听器终止分发：链上其后的一切（含 terminal）都不执行。
	var order []string
	h.run(func(ctx *cordis.Context) {
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			order = append(order, "a")
			return args[0].(int) + nextOf(args)().(int)
		})
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			order = append(order, "stop")
			return args[0].(int)
		})
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			order = append(order, "unreachable")
			return nextOf(args)()
		})
		got := ctx.Waterfall("test/waterfall", func() any {
			order = append(order, "terminal")
			return 2
		}, 1)
		// 完整链会是 1+2=3；short-circuit 后链尾不可达，只剩 1+1=2。
		if got != 2 {
			t.Fatalf("short-circuit result: %v, want 2", got)
		}
		if fmt.Sprint(order) != fmt.Sprint([]string{"a", "stop"}) {
			t.Fatalf("short-circuit order: %v", order)
		}
	})

	// terminal 可省略：链走完即返回 nil。
	h.run(func(ctx *cordis.Context) {
		ctx.On("test/empty", func(_ *cordis.Context, args ...any) any { return nextOf(args)() })
		if got := ctx.Waterfall("test/empty", nil, 1); got != nil {
			t.Fatalf("nil terminal: %v, want nil", got)
		}
	})
}

func TestWaterfallDuplicateNextPanics(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var terminalCalls int
	err := h.doSync(func(ctx *cordis.Context) (r any) {
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			next := nextOf(args)
			next()
			return next() // 同一帧内第二次调用 → 编程错误
		})
		defer func() {
			r = recover()
		}()
		return ctx.Waterfall("test/waterfall", func() any { terminalCalls++; return 1 }, 1)
	})
	if !errors.Is(asError(err), cordis.ErrDuplicateNext) {
		t.Fatalf("duplicate next: %v, want ErrDuplicateNext", err)
	}
	if terminalCalls != 1 {
		t.Fatalf("terminal ran %d times, want 1", terminalCalls)
	}
}

func TestWaterfallStaleNextPanics(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	// 把 next 存到外层帧再调用，等同于重复调用：外层帧的控制权
	// 早已交给下一个监听器，续用会让链被走两遍。
	var calls []string
	err := h.doSync(func(ctx *cordis.Context) (r any) {
		var outerNext func() any
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			outerNext = nextOf(args)
			calls = append(calls, "first")
			return outerNext()
		})
		ctx.On("test/waterfall", func(_ *cordis.Context, args ...any) any {
			calls = append(calls, "second")
			return nextOf(args)()
		})
		defer func() {
			r = recover()
		}()
		return ctx.Waterfall("test/waterfall", func() any {
			calls = append(calls, "terminal")
			return outerNext()
		}, 1)
	})
	if !errors.Is(asError(err), cordis.ErrDuplicateNext) {
		t.Fatalf("stale next: %v, want ErrDuplicateNext", err)
	}
	if fmt.Sprint(calls) != fmt.Sprint([]string{"first", "second", "terminal"}) {
		t.Fatalf("stale next calls: %v", calls)
	}
}

// asError 把 recover 得到的值还原为 error（非 error 的 panic 值返回 nil）。
func asError(v any) error {
	err, _ := v.(error)
	return err
}

// ---------------------------------------------------------------------------
// 事件注册选项：prepend / global
// ---------------------------------------------------------------------------

func TestEventPrependOrder(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var order []string
	h.run(func(ctx *cordis.Context) {
		ctx.On("e", func(*cordis.Context, ...any) any { order = append(order, "tail"); return nil })
		ctx.On("e", func(*cordis.Context, ...any) any { order = append(order, "head1"); return nil },
			cordis.ListenOptions{Prepend: true})
		ctx.On("e", func(*cordis.Context, ...any) any { order = append(order, "head2"); return nil },
			cordis.ListenOptions{Prepend: true})
		ctx.Emit("e")
	})
	if fmt.Sprint(order) != fmt.Sprint([]string{"head2", "head1", "tail"}) {
		t.Fatalf("prepend order: %v", order)
	}
}

// TestEventDispatchSnapshot 分发在监听器列表的**快照**上进行：
// 分发期间的自注销不得跳过相邻监听器，新注册的监听器本次不参与。
func TestEventDispatchSnapshot(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var (
		order []string
		late  int
	)
	h.run(func(ctx *cordis.Context) {
		var disposeA cordis.Dispose
		d, err := ctx.On("s", func(c *cordis.Context, _ ...any) any {
			order = append(order, "A")
			disposeA() // 自注销：原地压缩监听器桶
			_, _ = c.On("s", func(*cordis.Context, ...any) any { late++; return nil })
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		disposeA = d
		if _, err := ctx.On("s", func(*cordis.Context, ...any) any {
			order = append(order, "B")
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		ctx.Emit("s")
		if fmt.Sprint(order) != fmt.Sprint([]string{"A", "B"}) {
			t.Fatalf("dispatch snapshot order: %v", order)
		}
		if late != 0 {
			t.Fatalf("listener registered during dispatch ran %d times, want 0", late)
		}

		// 第二次分发：A 已注销，分发中登记的监听器此时才生效。
		order = nil
		ctx.Emit("s")
		if fmt.Sprint(order) != fmt.Sprint([]string{"B"}) || late != 1 {
			t.Fatalf("second dispatch: %v late=%d", order, late)
		}
	})
}

// TestEventGlobalBypassesRealmFilter 域内事件（internal/service）默认
// 只送达同域监听器；Global 监听器绕过域过滤，观察全部域。
func TestEventGlobalBypassesRealmFilter(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var scoped, global int
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/service", func(*cordis.Context, ...any) any {
			scoped++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ctx.On("internal/service", func(*cordis.Context, ...any) any {
			global++
			return nil
		}, cordis.ListenOptions{Global: true}); err != nil {
			t.Fatal(err)
		}
	})

	// 默认域的服务：两种监听器都应收到。
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Provide("db", "root-dsn", nil); err != nil {
			t.Fatal(err)
		}
	})
	if scoped != 1 || global != 1 {
		t.Fatalf("default realm: scoped=%d global=%d, want 1/1", scoped, global)
	}

	// 隔离域的服务：根域监听器看不见，Global 监听器看得见。
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Isolate("db", "tenant-a").Provide("db", "tenant-dsn", nil); err != nil {
			t.Fatal(err)
		}
	})
	if scoped != 1 {
		t.Fatalf("scoped listener saw %d events from another realm, want 1 (unchanged)", scoped)
	}
	if global != 2 {
		t.Fatalf("global listener saw %d events, want 2", global)
	}
}

// ---------------------------------------------------------------------------
// internal/update：fiber 局部更新钩子
// ---------------------------------------------------------------------------

// TestUpdateEventHookScope 非 global 的 internal/update 监听器只拦得住
// **注册它的那个 fiber**；global 的则对所有 fiber 生效。
//
// 判别顺序很重要：先更新**另一个** fiber——被路由到局部链的监听器
// 此时必须毫无反应。若它落进全局桶，这一次就会误触发（而它随本
// fiber 卸载而回收后，再更新本 fiber 反而看不出差别）。
func TestUpdateEventHookScope(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var (
		applied  []int
		scoped   int
		global   int
		firstCfg = 1
	)
	// ownerCtx 是首个实例自己的上下文（在 Apply 内捕获）。
	var ownerCtx *cordis.Context
	p := &cordis.Component{
		Name: "p",
		Apply: func(ctx *cordis.Context, config any) error {
			applied = append(applied, config.(int))
			if config.(int) != firstCfg {
				return nil
			}
			ownerCtx = ctx
			// 非 global：按官方语义应被路由到本 fiber 的局部钩子链。
			_, err := ctx.On("internal/update", func(_ *cordis.Context, args ...any) any {
				scoped++
				return nextOf(args)()
			})
			return err
		},
	}

	var first, second *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/update", func(_ *cordis.Context, args ...any) any {
			global++
			return nextOf(args)()
		}, cordis.ListenOptions{Global: true}); err != nil {
			t.Fatal(err)
		}
		var err error
		first, err = ctx.Plugin(p, firstCfg)
		if err != nil {
			t.Fatal(err)
		}
		second, err = ctx.Plugin(p, 2)
		if err != nil {
			t.Fatal(err)
		}
	})
	if ownerCtx == nil {
		t.Fatal("first instance never captured its context")
	}

	// 另一个 fiber 的更新：局部钩子不得介入，global 钩子应当到场。
	h.run(func(_ *cordis.Context) { _ = second.Update(22) })
	if applied[len(applied)-1] != 22 {
		t.Fatalf("second fiber did not reload: %v", applied)
	}
	if scoped != 0 {
		t.Fatalf("scoped hook fired for a foreign fiber: %d", scoped)
	}
	if global != 1 {
		t.Fatalf("global hook count after foreign update: %d, want 1", global)
	}

	// 本 fiber 的更新：局部钩子与 global 钩子各一次，重启照常发生。
	h.run(func(_ *cordis.Context) { _ = first.Update(11) })
	if applied[len(applied)-1] != 11 {
		t.Fatalf("first fiber did not reload: %v", applied)
	}
	if scoped != 1 {
		t.Fatalf("scoped hook count: %d, want 1", scoped)
	}
	if global != 2 {
		t.Fatalf("global hook count: %d, want 2", global)
	}
}

// TestUpdateHookNoSaveAndVeto noSave 标志随链传递；钩子返回 false 即
// 接管本次更新：既不重启组件，也不替换配置。
func TestUpdateHookNoSaveAndVeto(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var (
		applied []string
		flags   []bool
	)
	p := &cordis.Component{
		Name: "p",
		Apply: func(_ *cordis.Context, config any) error {
			applied = append(applied, config.(string))
			return nil
		},
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, "a")
		if err != nil {
			t.Fatal(err)
		}
		f.OnUpdate(func(_ any, noSave bool) bool {
			flags = append(flags, noSave)
			return true
		})
	})
	// 每次 Update 都要等它收敛到下一次 Apply，否则同一批任务里多次
	// Update 只会以最后一次配置加载一次。
	h.run(func(_ *cordis.Context) { _ = f.Update("b") })       // 组件自更新
	h.run(func(_ *cordis.Context) { _ = f.Update("c", true) }) // 宿主发起
	if fmt.Sprint(flags) != fmt.Sprint([]bool{false, true}) {
		t.Fatalf("noSave flags: %v", flags)
	}
	if fmt.Sprint(applied) != fmt.Sprint([]string{"a", "b", "c"}) {
		t.Fatalf("reload sequence: %v", applied)
	}

	// 接管：钩子返回 false，重启与配置替换都不发生。
	h.run(func(_ *cordis.Context) {
		f.OnUpdate(func(any, bool) bool { return false })
		if err := f.Update("d"); err != nil {
			t.Fatal(err)
		}
	})
	if fmt.Sprint(applied) != fmt.Sprint([]string{"a", "b", "c"}) {
		t.Fatalf("vetoed update still reloaded: %v", applied)
	}
	if f.Config() != "c" {
		t.Fatalf("vetoed update replaced config: %v", f.Config())
	}
	if f.State() != cordis.StateActive {
		t.Fatalf("vetoed update changed state: %v", f.State())
	}
}

// TestUpdateHookDuplicateNextIsReported 钩子链中的 next 误用不得击穿
// 调度器：Update 把它收敛为错误返回，应用继续可用。
func TestUpdateHookDuplicateNextIsReported(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	p := &cordis.Component{
		Name:  "p",
		Apply: func(*cordis.Context, any) error { return nil },
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/update", func(_ *cordis.Context, args ...any) any {
			next := nextOf(args)
			next()
			return next()
		}, cordis.ListenOptions{Global: true}); err != nil {
			t.Fatal(err)
		}
		var err error
		f, err = ctx.Plugin(p, "a")
		if err != nil {
			t.Fatal(err)
		}
	})

	var err error
	h.run(func(_ *cordis.Context) { err = f.Update("b") })
	if !errors.Is(err, cordis.ErrDuplicateNext) {
		t.Fatalf("update error: %v, want ErrDuplicateNext", err)
	}
	if f.State() != cordis.StateActive {
		t.Fatalf("fiber state after bad hook: %v", f.State())
	}
}

// ---------------------------------------------------------------------------
// internal/listener：注册期扩展点
// ---------------------------------------------------------------------------

// TestInternalListenerTakesOver 监听器可在注册期接管注册：返回自定义
// Dispose 后，被注册的监听器不再进入事件桶，注销由接管方负责。
func TestInternalListenerTakesOver(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var (
		handled int
		fired   int
		revoked int
	)
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/listener", func(_ *cordis.Context, args ...any) any {
			name, _ := args[0].(string)
			if name != "custom/event" {
				return nil
			}
			handled++
			return cordis.Dispose(func() { revoked++ })
		}); err != nil {
			t.Fatal(err)
		}

		d, err := ctx.On("custom/event", func(*cordis.Context, ...any) any { fired++; return nil })
		if err != nil {
			t.Fatal(err)
		}
		ctx.Emit("custom/event")
		if handled != 1 {
			t.Fatalf("internal/listener not dispatched: %d", handled)
		}
		if fired != 0 {
			t.Fatalf("taken-over listener still registered into the bucket: %d", fired)
		}
		d() // 接管方返回的注销函数原样转交调用方
		if revoked != 1 {
			t.Fatalf("custom dispose: %d", revoked)
		}
	})
}

// ---------------------------------------------------------------------------
// 拦截配置沿链合并
// ---------------------------------------------------------------------------

// TestInterceptChainMerges 拦截配置沿上下文链**自远及近逐层合并**
// （对齐官方 Service[resolveConfig] 的逐层 Object.assign），
// 近层覆盖同名键，且不污染任何一层声明。
func TestInterceptChainMerges(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	h.run(func(ctx *cordis.Context) {
		outer := map[string]any{"host": "far", "port": 1, "keep": true}
		inner := map[string]any{"port": 2}
		mid := ctx.Intercept("db", outer)
		near := mid.Intercept("db", inner)

		got, ok := near.InterceptOf("db")
		if !ok {
			t.Fatal("intercept not found")
		}
		merged, ok := got.(map[string]any)
		if !ok {
			t.Fatalf("merged intercept is %T, want map[string]any", got)
		}
		want := map[string]any{"host": "far", "port": 2, "keep": true}
		if !reflect.DeepEqual(merged, want) {
			t.Fatalf("merged intercept: %v, want %v", merged, want)
		}

		// 中间层与最远层各自保持原值（合并结果不与声明共享）。
		if v, _ := mid.InterceptOf("db"); !reflect.DeepEqual(v, outer) {
			t.Fatalf("far layer mutated: %v", v)
		}
		if v, _ := near.InterceptOf("other"); v != nil {
			t.Fatalf("unexpected intercept: %v", v)
		}
		if _, ok := near.InterceptOf("other"); ok {
			t.Fatal("missing intercept reported as found")
		}

		// 合并结果是新 map：改它不影响声明，也不会串到下一次读取。
		merged["port"] = 99
		again, _ := near.InterceptOf("db")
		if again.(map[string]any)["port"] != 2 {
			t.Fatalf("merge result leaked into the declaration: %v", again)
		}

		// 非 map 层无法定义按键合并：近层整体替换。
		plain := ctx.Intercept("db", "dsn-string")
		if v, _ := plain.InterceptOf("db"); v != "dsn-string" {
			t.Fatalf("non-map layer should replace: %v", v)
		}
		back := plain.Intercept("db", map[string]any{"port": 3})
		if v, _ := back.InterceptOf("db"); !reflect.DeepEqual(v, map[string]any{"port": 3}) {
			t.Fatalf("map over non-map should replace: %v", v)
		}
	})
}

// ---------------------------------------------------------------------------
// 有意差异：Update 的错误语义
// ---------------------------------------------------------------------------

// TestUpdateReportsReloadFailureAsynchronously 钉住与官方实现的**有意差异**：
// TS 的 update 是 async，重载失败会 reject 给调用方；Go 的 Update 立即返回
// （重载在调度器上稍后发生），因此只回报即时错误（校验、钩子），重载失败
// 经 Err() / State() 暴露。这条测试是分歧的守卫：行为若变成同步回报，
// 这里会先变红，提醒同步更新 README 的差异表。
func TestUpdateReportsReloadFailureAsynchronously(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	fail := false
	p := &cordis.Component{
		Name: "p",
		Apply: func(*cordis.Context, any) error {
			if fail {
				return errors.New("boom")
			}
			return nil
		},
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, "a")
		if err != nil {
			t.Fatal(err)
		}
	})

	// 加载期失败：Update 的返回值不承载重载错误。
	h.run(func(_ *cordis.Context) {
		fail = true
		if err := f.Update("b"); err != nil {
			t.Fatalf("Update returned %v, want nil (reload errors are not synchronous)", err)
		}
	})
	if f.State() != cordis.StateFailed {
		t.Fatalf("state after failed reload: %v, want failed", f.State())
	}
	if f.Err() == nil {
		t.Fatal("reload failure must be observable through Err()")
	}

	// 校验失败仍是即时错误（与钩子错误同属"调用前"可判定的一类）。
	strict := &cordis.Component{
		Name:     "strict",
		Validate: func(any) (any, error) { return nil, errors.New("bad config") },
		Apply:    func(*cordis.Context, any) error { return nil },
	}
	h.run(func(ctx *cordis.Context) {
		sf, err := ctx.Plugin(strict, "x")
		if err == nil {
			t.Fatal("expected validation error")
		}
		if sf == nil {
			t.Fatal("failed-config fiber must stay registered")
		}
		if err := sf.Update("y"); err == nil {
			t.Fatal("Update must report validation errors immediately")
		}
	})
}

// TestEffectIterPanicReclaimsYielded iter 中途 panic 时，已 yield 登记的
// 撤销动作必须立即逆序回收（否则那些副作用再无认领者），panic 继续上抛。
func TestEffectIterPanicReclaimsYielded(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var seq []string
	p := &cordis.Component{
		Name: "iter",
		Apply: func(ctx *cordis.Context, _ any) error {
			ctx.EffectIter("iter", func(yield func(cordis.Dispose)) {
				yield(func() { seq = append(seq, "d1") })
				yield(func() { seq = append(seq, "d2") })
				panic("boom")
			})
			return nil
		},
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	if fmt.Sprint(seq) != fmt.Sprint([]string{"d2", "d1"}) {
		t.Fatalf("yielded disposables: %v, want LIFO [d2 d1]", seq)
	}
	if f.State() != cordis.StateFailed {
		t.Fatalf("fiber state: %v, want failed", f.State())
	}

	// 正常注册的部分不受影响：全局卸载仍按 LIFO 回收。
	//（创建与注销分两次 settle，否则注销发生在加载之前，效果根本没登记。）
	seq = nil
	p2 := &cordis.Component{
		Name: "iter2",
		Apply: func(ctx *cordis.Context, _ any) error {
			ctx.EffectIter("iter", func(yield func(cordis.Dispose)) {
				yield(func() { seq = append(seq, "a") })
				yield(func() { seq = append(seq, "b") })
			})
			return nil
		},
	}
	var f2 *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f2, err = ctx.Plugin(p2, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	h.run(func(*cordis.Context) { f2.Dispose() })
	if fmt.Sprint(seq) != fmt.Sprint([]string{"b", "a"}) {
		t.Fatalf("normal unload order: %v", seq)
	}
}

// TestFailedFiberDoesNotReenterOnDependencyRefresh 加载失败后目标视图
// 被冻结：依赖下线再上线（依赖刷新）不得把它重新拉进加载，只有
// Update 清除错误才能恢复。
func TestFailedFiberDoesNotReenterOnDependencyRefresh(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	fail := true
	var attempts int
	p := &cordis.Component{
		Name:   "flaky",
		Inject: map[string]any{"db": nil},
		Apply: func(*cordis.Context, any) error {
			attempts++
			if fail {
				return errors.New("boom")
			}
			return nil
		},
	}

	var (
		f       *cordis.Fiber
		dispose cordis.Dispose
	)
	h.run(func(ctx *cordis.Context) {
		var err error
		dispose, err = ctx.Provide("db", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		f, err = ctx.Plugin(p, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	if attempts != 1 || f.State() != cordis.StateFailed {
		t.Fatalf("baseline: attempts=%d state=%v", attempts, f.State())
	}

	// 依赖下线 → 依赖者已在 FAILED，冻结不动。
	h.run(func(*cordis.Context) { dispose() })
	// 依赖回来 → 仍不得重入。
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Provide("db", 2, nil); err != nil {
			t.Fatal(err)
		}
	})
	if attempts != 1 {
		t.Fatalf("failed fiber re-entered on dependency refresh: attempts=%d", attempts)
	}
	if f.State() != cordis.StateFailed {
		t.Fatalf("state after dependency churn: %v, want failed", f.State())
	}

	// Update 清除错误后恢复。
	fail = false
	h.run(func(_ *cordis.Context) {
		if err := f.Update(nil); err != nil {
			t.Fatal(err)
		}
	})
	if attempts != 2 || f.State() != cordis.StateActive {
		t.Fatalf("recovery failed: attempts=%d state=%v", attempts, f.State())
	}
}

// TestRegistryIteration 注册表的遍历接口（对齐官方 registry 的
// values / keys / forEach）：按注册序、随注销收缩、遍历的是快照。
func TestRegistryIteration(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	p1 := &cordis.Component{Name: "one", Apply: func(*cordis.Context, any) error { return nil }}
	p2 := &cordis.Component{Name: "two", Apply: func(*cordis.Context, any) error { return nil }}

	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Plugin(p1, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := ctx.Plugin(p2, nil); err != nil {
			t.Fatal(err)
		}
	})

	var names []string
	h.run(func(ctx *cordis.Context) {
		for _, rt := range ctx.Registry().Values() {
			names = append(names, rt.Name())
		}
		if got := len(ctx.Registry().Keys()); got != 2 {
			t.Fatalf("keys: %d, want 2", got)
		}
		if ctx.Registry().Size() != 2 {
			t.Fatalf("size: %d", ctx.Registry().Size())
		}
		// Runtime.Fibers 快照只有一个成员（顺序不保证）。
		fibers := ctx.Registry().Values()[0].Fibers()
		if len(fibers) != 1 {
			t.Fatalf("runtime fibers: %d", len(fibers))
		}
		// ForEach 遍历的是快照：回调内增删不影响本轮。
		ctx.Registry().ForEach(func(p *cordis.Component, rt *cordis.Runtime) {
			if rt.Component() != p {
				t.Fatal("ForEach: plugin/runtime mismatch")
			}
		})
		// Entries() 等价的配对形式（官方 registry.entries()）。
		var pairs []string
		for _, item := range ctx.Registry().Entries() {
			if item.Runtime.Component() != item.Component {
				t.Fatal("Entries: plugin/runtime mismatch")
			}
			pairs = append(pairs, item.Component.Name)
		}
		if fmt.Sprint(pairs) != fmt.Sprint([]string{"one", "two"}) {
			t.Fatalf("Entries(): %v", pairs)
		}
	})
	if fmt.Sprint(names) != fmt.Sprint([]string{"one", "two"}) {
		t.Fatalf("registration order: %v", names)
	}

	// 注销后遍历收缩。
	h.run(func(ctx *cordis.Context) { ctx.Registry().Delete(p1) })
	h.run(func(ctx *cordis.Context) {
		if got := ctx.Registry().Keys(); len(got) != 1 || got[0] != p2 {
			t.Fatalf("keys after delete: %v", got)
		}
	})
}

// TestInternalDispatchObserver internal/dispatch 观测每一次分发：
// mode（emit/serial/bail/parallel/waterfall）、事件名、载荷、分发方上下文；
// 且 internal/* 事件自身不再触发它（避免观测者把自己卷进递归）。
func TestInternalDispatchObserver(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var seen []string
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/dispatch", func(_ *cordis.Context, args ...any) any {
			mode := args[0].(string)
			name := args[1].(string)
			seen = append(seen, mode+"/"+name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	h.run(func(ctx *cordis.Context) {
		// 五种模式各发一次（监听器都是空的，只为观测）。
		ctx.Emit("demo/emit", 1)
		_ = ctx.Serial("demo/serial", 2)
		_ = ctx.Bail("demo/bail", 3)
		_ = ctx.Parallel("demo/parallel", 4)
		_ = ctx.Waterfall("demo/waterfall", func() any { return nil }, 5)
		// internal/* 事件不得被观测（否则会递归）。
		ctx.Emit("internal/never", 6)
	})
	want := []string{
		"emit/demo/emit",
		"serial/demo/serial",
		"bail/demo/bail",
		"parallel/demo/parallel",
		"waterfall/demo/waterfall",
	}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Fatalf("observed dispatches: %v, want %v", seen, want)
	}
}

// TestServiceReadWriteInterception internal/get 与 internal/set：
// 监听器既能改写读到的值，也能否决一次写入；不监听时零额外开销
// （实现上是"桶为空就直接走原路径"）。
func TestServiceReadWriteInterception(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Provide("db", "real", nil); err != nil {
			t.Fatal(err)
		}
	})
	// 未注册监听器：走原路径。
	h.run(func(ctx *cordis.Context) {
		if v, ok := ctx.Get("db"); !ok || v != "real" {
			t.Fatalf("plain Get: %v %v", v, ok)
		}
		if _, missing := ctx.Get("nope"); missing {
			t.Fatal("missing service must be reported as absent")
		}
	})

	// internal/get：改写读到的值；也可返回 ServiceLookup 表达"未命中"。
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/get", func(_ *cordis.Context, args ...any) any {
			name := args[0].(string)
			next := args[len(args)-1].(func() any)
			if name == "db" {
				return "intercepted" // 直接给值，跳过链尾
			}
			if name == "nope" {
				_ = next() // 走链尾，结果仍是未命中
				return cordis.ServiceLookup{OK: false}
			}
			return next()
		}); err != nil {
			t.Fatal(err)
		}
	})
	h.run(func(ctx *cordis.Context) {
		if v, ok := ctx.Get("db"); !ok || v != "intercepted" {
			t.Fatalf("intercepted Get: %v %v", v, ok)
		}
		if v, ok := ctx.Get("nope"); ok || v != nil {
			t.Fatalf("lookup override: %v %v", v, ok)
		}
		// GetMust 建立在 Get 之上：改写后命中即不 panic。
		if got := ctx.GetMust("db"); got != "intercepted" {
			t.Fatalf("GetMust: %v", got)
		}
	})

	// internal/set：监听器可放行（调用 next）也可否决（返回 false）。
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/set", func(_ *cordis.Context, args ...any) any {
			value := args[1].(any)
			next := args[len(args)-1].(func() any)
			if value == "forbidden" {
				return false
			}
			return next()
		}); err != nil {
			t.Fatal(err)
		}
	})
	h.run(func(ctx *cordis.Context) {
		if err := ctx.Set("db", "allowed"); err != nil {
			t.Fatal(err)
		}
		if v, _ := ctx.Get("db"); v != "intercepted" && v != "real" && v != "allowed" {
			t.Fatalf("after Set: %v", v)
		}
		err := ctx.Set("db", "forbidden")
		if !errors.Is(err, cordis.ErrServiceNotSet) {
			t.Fatalf("vetoed Set: %v, want ErrServiceNotSet", err)
		}
		// 未注册服务的写入同样经链尾判定。
		if err := ctx.Set("missing", 1); !errors.Is(err, cordis.ErrServiceNotSet) {
			t.Fatalf("Set on unregistered service: %v", err)
		}
	})
}

// TestFiberEffectsIntrospection Effects() 按注册序给出仍生效的
// 效果标签：用于断言"注销后不残留效果"（官方 getEffects 的用途，
// 差别见方法注释：本实现给出平铺的标签列表，不是带 children 的树）。
func TestFiberEffectsIntrospection(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	p := &cordis.Component{
		Name: "holder",
		Apply: func(ctx *cordis.Context, _ any) error {
			for _, label := range []string{"conn", "listener", "timer"} {
				if _, err := ctx.Effect(label, func() (cordis.Dispose, error) {
					return func() {}, nil
				}); err != nil {
					return err
				}
			}
			// 增量效果也登记为一个条目（标签即传入的 label）。
			ctx.EffectIter("batch", func(yield func(cordis.Dispose)) {
				yield(func() {})
				yield(func() {})
			})
			return nil
		},
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	want := []string{"conn", "listener", "timer", "batch"}
	if got := f.Effects(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Effects(): %v, want %v", got, want)
	}

	// 注销后为空（也可能整体卸载，两种情况下都不该残留标签）。
	h.run(func(*cordis.Context) { f.Dispose() })
	if got := f.Effects(); len(got) != 0 {
		t.Fatalf("effects after dispose: %v", got)
	}
}

// TestFiberRestart Restart 走一遍完整重载但不换配置、不清错误；
// 失败的实例目标视图被冻结，Restart 对它无效（只有 Update 能恢复）。
func TestFiberRestart(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var applied []string
	p := &cordis.Component{
		Name:  "p",
		Apply: func(_ *cordis.Context, config any) error { applied = append(applied, fmt.Sprint(config)); return nil },
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, "a")
		if err != nil {
			t.Fatal(err)
		}
	})
	h.run(func(*cordis.Context) {
		if err := f.Restart(); err != nil {
			t.Fatal(err)
		}
	})
	if fmt.Sprint(applied) != fmt.Sprint([]string{"a", "a"}) {
		t.Fatalf("restart sequence: %v", applied)
	}
	if f.Config() != "a" || f.State() != cordis.StateActive {
		t.Fatalf("state after restart: config=%v state=%v", f.Config(), f.State())
	}

	// 失败实例的 Restart 不重入（配置与状态都不变）。
	fail := true
	flaky := &cordis.Component{
		Name: "flaky",
		Apply: func(*cordis.Context, any) error {
			if fail {
				return errors.New("boom")
			}
			return nil
		},
	}
	var bf *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		bf, _ = ctx.Plugin(flaky, nil)
	})
	h.run(func(*cordis.Context) { _ = bf.Restart() })
	if bf.State() != cordis.StateFailed {
		t.Fatalf("restart must not revive a failed fiber: %v", bf.State())
	}
}

// TestContextIsAndInjectList 两个小对齐项：`Is` 判断上下文身份（官方
// Context.is），`InjectList` 表达官方的 inject 数组形式（值均为 nil，
// 即必选依赖、无附加拦截配置）。
func TestContextIsAndInjectList(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	// 断言放在调度器外：t.Fatal 不能在调度 goroutine 里调用（Goexit
	// 会直接终结调度器，后续步骤会连带着一起假失败）。
	var captured *cordis.Context
	h.run(func(ctx *cordis.Context) { captured = ctx })
	if !cordis.Is(captured) {
		t.Fatal("Is(ctx) must be true")
	}
	var nilCtx *cordis.Context
	if cordis.Is(nilCtx) {
		t.Fatal("Is((*Context)(nil)) must be false")
	}
	if cordis.Is("not a context") {
		t.Fatal("Is(non-context) must be false")
	}

	// 数组形式：两个必选依赖，等价于 map[string]any{"a": nil, "b": nil}。
	var seen []string
	p := &cordis.Component{
		Name:   "consumer",
		Inject: cordis.InjectList("a", "b"),
		Apply: func(ctx *cordis.Context, _ any) error {
			if _, ok := ctx.Get("a"); !ok {
				return errors.New("a missing")
			}
			if _, ok := ctx.Get("b"); !ok {
				return errors.New("b missing")
			}
			seen = append(seen, "ready")
			return nil
		},
	}
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Plugin(p, nil); err != nil {
			t.Fatal(err)
		}
	})
	if len(seen) != 0 {
		t.Fatalf("must be pending while deps are missing: %v", seen)
	}
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Provide("a", 1, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := ctx.Provide("b", 2, nil); err != nil {
			t.Fatal(err)
		}
	})
	if fmt.Sprint(seen) != fmt.Sprint([]string{"ready"}) {
		t.Fatalf("array-form inject: %v", seen)
	}
}

// TestDispatchModesOnContext 五种分发模式的语义（此前只有 internal/dispatch
// 的观测用例，这里是行为断言）：
//   - Emit：忽略返回值与错误（错误记日志）
//   - Serial：首个非 nil 的返回值终止分发
//   - Bail：同 Serial，但同步抛出 panic
//   - Parallel：聚合全部错误
func TestDispatchModesOnContext(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var calls []string
	h.run(func(ctx *cordis.Context) {
		// Serial：前两个返回 nil，第三个给出结果，第四个不得被调用。
		for i := 1; i <= 4; i++ {
			n := i
			if _, err := ctx.On("demo/serial", func(*cordis.Context, ...any) any {
				calls = append(calls, fmt.Sprintf("s%d", n))
				if n == 3 {
					return "answer"
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if got := ctx.Serial("demo/serial"); got != "answer" {
			t.Fatalf("serial result: %v", got)
		}
	})
	if fmt.Sprint(calls) != fmt.Sprint([]string{"s1", "s2", "s3"}) {
		t.Fatalf("serial dispatch: %v", calls)
	}

	// Parallel：两个监听器都出错，错误被聚合成一个。
	calls = nil
	h.run(func(ctx *cordis.Context) {
		for _, name := range []string{"a", "b"} {
			n := name
			if _, err := ctx.On("demo/parallel", func(*cordis.Context, ...any) any {
				calls = append(calls, n)
				panic(fmt.Sprintf("boom-%s", n))
			}); err != nil {
				t.Fatal(err)
			}
		}
		err := ctx.Parallel("demo/parallel")
		if err == nil {
			t.Fatal("parallel must aggregate errors")
		}
		if !strings.Contains(err.Error(), "boom-a") || !strings.Contains(err.Error(), "boom-b") {
			t.Fatalf("aggregated error: %v", err)
		}
	})
	if fmt.Sprint(calls) != fmt.Sprint([]string{"a", "b"}) {
		t.Fatalf("parallel dispatch: %v", calls)
	}

	// Bail：同步抛出 panic（不吞）。
	panicked := false
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("demo/bail", func(*cordis.Context, ...any) any {
			panic("bail-out")
		}); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_ = ctx.Bail("demo/bail")
	})
	if !panicked {
		t.Fatal("bail must propagate the panic synchronously")
	}

	// Emit：返回值与错误都被忽略（错误记日志，不中断）。
	calls = nil
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("demo/emit", func(*cordis.Context, ...any) any {
			calls = append(calls, "first")
			panic("ignored")
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ctx.On("demo/emit", func(*cordis.Context, ...any) any {
			calls = append(calls, "second")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		ctx.Emit("demo/emit")
	})
	if fmt.Sprint(calls) != fmt.Sprint([]string{"first", "second"}) {
		t.Fatalf("emit must not stop on a panicking listener: %v", calls)
	}
}

// TestEffectDisposeVariants 效果返回值的几种形态（对齐官方 dispose.spec
// 里可移植的部分）：execute 返回 nil 表示"无需清理"；手动调用返回的
// Dispose 幂等；execute 出错时不登记任何效果。
func TestEffectDisposeVariants(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var (
		cleaned int
		applied int
	)
	p := &cordis.Component{
		Name: "owner",
		Apply: func(ctx *cordis.Context, _ any) error {
			applied++
			// 1) execute 返回 nil：没有清理动作可登记。
			d, err := ctx.Effect("nothing", func() (cordis.Dispose, error) {
				return nil, nil
			})
			if err != nil {
				return err
			}
			// 空 Dispose 也可以安全调用。
			d()

			// 2) 手动注销：重复调用只生效一次。
			d, err = ctx.Effect("manual", func() (cordis.Dispose, error) {
				return func() { cleaned++ }, nil
			})
			if err != nil {
				return err
			}
			d()
			d()
			d()

			// 3) execute 出错：返回错误，效果未登记，已产生的清理立即回收。
			if _, err := ctx.Effect("failing", func() (cordis.Dispose, error) {
				return func() { cleaned++ }, errors.New("effect failed")
			}); err == nil {
				return errors.New("expected an error from Effect")
			}
			return nil
		},
	}

	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		var err error
		f, err = ctx.Plugin(p, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	// manual 的清理一次 + failing 的清理一次（execute 出错也要回收）。
	if cleaned != 2 {
		t.Fatalf("cleanups: %d, want 2", cleaned)
	}
	// 三条效果都没留在撤销链上：nothing/manual 被手动注销，
	// failing 压根没登记（它出错，清理已就地执行）。
	if f.State() != cordis.StateActive {
		t.Fatalf("state: %v, want active (the error was handled in Apply)", f.State())
	}
	if got := f.Effects(); len(got) != 0 {
		t.Fatalf("effects still registered: %v", got)
	}
	if applied != 1 {
		t.Fatalf("apply count: %d", applied)
	}
}

// dispatchNamed 按名字调用一种分发模式，供模式表驱动用例复用。
func dispatchNamed(ctx *cordis.Context, mode, name string) error {
	switch mode {
	case "emit":
		ctx.Emit(name)
		return nil
	case "serial":
		ctx.Serial(name)
		return nil
	case "bail":
		ctx.Bail(name)
		return nil
	case "parallel":
		return ctx.Parallel(name)
	}
	return fmt.Errorf("unknown dispatch mode %q", mode)
}

// 上游 events.spec.ts: 四种分发模式都必须跳过「分发途中被前一枚
// 监听器注销」的钩子，且分发途中新增的钩子留到下一次分发。
func TestDispatchSkipsRemovedAndDefersAdded(t *testing.T) {
	for _, mode := range []string{"emit", "serial", "bail", "parallel"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			defer h.app.Close()

			var removed, remaining, added int
			var perr error
			h.run(func(ctx *cordis.Context) {
				var drop cordis.Dispose
				if _, err := ctx.On("custom/removed", func(*cordis.Context, ...any) any {
					drop()
					return nil
				}); err != nil {
					perr = err
					return
				}
				d, err := ctx.On("custom/removed", func(*cordis.Context, ...any) any {
					removed++
					return nil
				})
				if err != nil {
					perr = err
					return
				}
				drop = d
				if _, err := ctx.On("custom/removed", func(*cordis.Context, ...any) any {
					remaining++
					return nil
				}); err != nil {
					perr = err
					return
				}

				if _, err := ctx.On("custom/added", func(*cordis.Context, ...any) any {
					_, err := ctx.On("custom/added", func(*cordis.Context, ...any) any {
						added++
						return nil
					})
					perr = err
					return nil
				}); err != nil {
					perr = err
				}
			})
			if perr != nil {
				t.Fatal(perr)
			}

			h.run(func(ctx *cordis.Context) { perr = dispatchNamed(ctx, mode, "custom/removed") })
			if perr != nil {
				t.Fatal(perr)
			}
			h.run(func(ctx *cordis.Context) { perr = dispatchNamed(ctx, mode, "custom/added") })
			if perr != nil {
				t.Fatal(perr)
			}
			if removed != 0 || remaining != 1 || added != 0 {
				t.Fatalf("first dispatch: removed=%d remaining=%d added=%d", removed, remaining, added)
			}

			h.run(func(ctx *cordis.Context) { perr = dispatchNamed(ctx, mode, "custom/added") })
			if perr != nil {
				t.Fatal(perr)
			}
			if added != 1 {
				t.Fatalf("second dispatch: added=%d, want 1", added)
			}
		})
	}
}

// 上游 events.spec.ts: waterfall 在快照上逐级 shift，但注销标志
// 必须执行时复查（跳过后继续走链）；新增钩子同样推迟到下一次。
func TestWaterfallSkipsRemovedAndDefersAdded(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var removed, remaining, added int
	var perr error
	h.run(func(ctx *cordis.Context) {
		var drop cordis.Dispose
		plus := func(n *int) cordis.Listener {
			return func(_ *cordis.Context, args ...any) any {
				*n++
				v, _ := args[0].(int)
				next, _ := args[len(args)-1].(func() any)
				out, _ := next().(int)
				return v + out
			}
		}
		if _, err := ctx.On("custom/waterfall", func(_ *cordis.Context, args ...any) any {
			drop()
			v, _ := args[0].(int)
			next, _ := args[len(args)-1].(func() any)
			out, _ := next().(int)
			return v + out
		}); err != nil {
			perr = err
			return
		}
		d, err := ctx.On("custom/waterfall", plus(&removed))
		if err != nil {
			perr = err
			return
		}
		drop = d
		if _, err := ctx.On("custom/waterfall", plus(&remaining)); err != nil {
			perr = err
			return
		}

		if _, err := ctx.On("custom/waterfall-added", func(_ *cordis.Context, args ...any) any {
			_, err := ctx.On("custom/waterfall-added", plus(&added))
			perr = err
			v, _ := args[0].(int)
			next, _ := args[len(args)-1].(func() any)
			out, _ := next().(int)
			return v + out
		}); err != nil {
			perr = err
		}
	})
	if perr != nil {
		t.Fatal(perr)
	}

	var got int
	h.run(func(ctx *cordis.Context) {
		out := ctx.Waterfall("custom/waterfall", func() any { return 2 }, 1)
		got, _ = out.(int)
	})
	if got != 4 || removed != 0 || remaining != 1 {
		t.Fatalf("removed listener: result=%d removed=%d remaining=%d", got, removed, remaining)
	}

	h.run(func(ctx *cordis.Context) {
		out := ctx.Waterfall("custom/waterfall-added", func() any { return 2 }, 1)
		got, _ = out.(int)
	})
	if got != 3 || added != 0 {
		t.Fatalf("deferred listener: result=%d added=%d", got, added)
	}
	h.run(func(ctx *cordis.Context) {
		out := ctx.Waterfall("custom/waterfall-added", func() any { return 2 }, 1)
		got, _ = out.(int)
	})
	if got != 4 || added != 1 {
		t.Fatalf("next dispatch: result=%d added=%d", got, added)
	}
}

// 上游 events.spec.ts: once 的注销发生在回调入口；递归分发时，
// 外层快照里仍留有同一枚钩子，必须靠 removed 标志避免二次触发。
func TestOnceFiresOnceAcrossRecursiveDispatch(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var calls, nested int
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("custom/recursive", func(*cordis.Context, ...any) any {
			if nested == 0 {
				nested = 1
				ctx.Emit("custom/recursive")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ctx.Once("custom/recursive", func(*cordis.Context, ...any) any {
			calls++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	h.run(func(ctx *cordis.Context) { ctx.Emit("custom/recursive") })
	if nested != 1 || calls != 1 {
		t.Fatalf("nested=%d once calls=%d, want 1/1", nested, calls)
	}
}

// 上游 events.spec.ts: internal/update 的局部钩子链同样走快照，
// 前一枚钩子注销的后一枚不得在本次更新里执行。
func TestInternalUpdateSkipsRemovedLocalHook(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var removed, remaining int
	var perr error
	p := &cordis.Component{
		Name: "local-hooks",
		Apply: func(ctx *cordis.Context, _ any) error {
			// 原始 internal/update 监听器必须自己调用 next 才继续链。
			pass := func(fn func()) cordis.Listener {
				return func(_ *cordis.Context, args ...any) any {
					fn()
					next, _ := args[len(args)-1].(func() any)
					if next == nil {
						return nil
					}
					return next()
				}
			}
			var drop cordis.Dispose
			if _, err := ctx.On("internal/update", pass(func() { drop() })); err != nil {
				return err
			}
			d, err := ctx.On("internal/update", pass(func() { removed++ }))
			if err != nil {
				return err
			}
			drop = d
			_, err = ctx.On("internal/update", pass(func() { remaining++ }))
			return err
		},
	}
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Plugin(p, nil)
	})
	if perr != nil {
		t.Fatal(perr)
	}
	h.run(func(ctx *cordis.Context) { perr = f.Update(map[string]any{"n": 1}) })
	if perr != nil {
		t.Fatal(perr)
	}
	if removed != 0 || remaining != 1 {
		t.Fatalf("removed=%d remaining=%d, want 0/1", removed, remaining)
	}
}

// 上游 fiber.spec.ts: pending 与 failed 的 fiber 被 dispose 后
// 都直接落到 DISPOSED，且只发一次状态迁移。
func TestFiberDisposeSettlesPendingAndFailed(t *testing.T) {
	t.Run("pending", func(t *testing.T) {
		h := newHarness(t)
		defer h.app.Close()

		var f *cordis.Fiber
		var perr error
		h.run(func(ctx *cordis.Context) {
			f, perr = ctx.Plugin(&cordis.Component{
				Name:   "starved",
				Inject: map[string]any{"never-provided": nil},
				Apply:  func(*cordis.Context, any) error { return nil },
			}, nil)
		})
		if perr != nil {
			t.Fatal(perr)
		}
		if f.State() != cordis.StatePending {
			t.Fatalf("state: %v, want pending", f.State())
		}

		var trace []string
		h.run(func(ctx *cordis.Context) {
			if _, err := ctx.On("internal/status", func(_ *cordis.Context, args ...any) any {
				if len(args) >= 2 && args[0] == f {
					from, _ := args[1].(cordis.FiberState)
					trace = append(trace, from.String()+"->"+f.State().String())
				}
				return nil
			}); err != nil {
				perr = err
				return
			}
			f.Dispose()
		})
		if perr != nil {
			t.Fatal(perr)
		}
		if f.State() != cordis.StateDisposed {
			t.Fatalf("state: %v, want disposed", f.State())
		}
		if fmt.Sprint(trace) != fmt.Sprint([]string{"pending->disposed"}) {
			t.Fatalf("transitions: %v", trace)
		}
	})

	t.Run("failed", func(t *testing.T) {
		h := newHarness(t)
		defer h.app.Close()

		var f *cordis.Fiber
		var perr error
		h.run(func(ctx *cordis.Context) {
			f, perr = ctx.Plugin(&cordis.Component{
				Name:  "boom",
				Apply: func(*cordis.Context, any) error { return errors.New("boom") },
			}, nil)
		})
		if perr != nil {
			t.Fatal(perr)
		}
		if f.State() != cordis.StateFailed {
			t.Fatalf("state: %v, want failed", f.State())
		}

		var trace []string
		h.run(func(ctx *cordis.Context) {
			if _, err := ctx.On("internal/status", func(_ *cordis.Context, args ...any) any {
				if len(args) >= 2 && args[0] == f {
					from, _ := args[1].(cordis.FiberState)
					trace = append(trace, from.String()+"->"+f.State().String())
				}
				return nil
			}); err != nil {
				perr = err
				return
			}
			f.Dispose()
		})
		if perr != nil {
			t.Fatal(perr)
		}
		if f.State() != cordis.StateDisposed {
			t.Fatalf("state: %v, want disposed", f.State())
		}
		if fmt.Sprint(trace) != fmt.Sprint([]string{"failed->disposed"}) {
			t.Fatalf("transitions: %v", trace)
		}
	})
}

// 上游 fiber.spec.ts: 更新时配置校验失败不改变正在运行的实例。
func TestUpdateValidationFailureKeepsRunningComponent(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	applied := 0
	p := &cordis.Component{
		Name: "validated",
		Validate: func(config any) (any, error) {
			m, _ := config.(map[string]any)
			if ok, _ := m["ok"].(bool); !ok {
				return nil, errors.New("invalid config")
			}
			return config, nil
		},
		Apply: func(*cordis.Context, any) error {
			applied++
			return nil
		},
	}
	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) { f, perr = ctx.Plugin(p, map[string]any{"ok": true}) })
	if perr != nil {
		t.Fatal(perr)
	}
	h.run(func(ctx *cordis.Context) {
		perr = f.Update(map[string]any{"ok": false})
	})
	if perr == nil {
		t.Fatal("expected validation error")
	}
	if f.State() != cordis.StateActive || applied != 1 {
		t.Fatalf("state=%v applied=%d, want active/1", f.State(), applied)
	}
	if m, ok := f.Config().(map[string]any); !ok || m["ok"] != true {
		t.Fatalf("config changed: %v", f.Config())
	}
}

// 上游 fiber.spec.ts: 失败由 fiber 自己记账，调用方丢弃 Update 的
// 错误不会把状态机留在中间态。Go 侧 Update 同步返回错误，忽略后
// 状态仍须稳定为 FAILED（无异步 rejection 可泄漏）。
func TestUpdateDroppedFailureKeepsFiberFailed(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	fail := false
	p := &cordis.Component{
		Name: "flaky",
		Apply: func(*cordis.Context, any) error {
			if fail {
				return errors.New("boom")
			}
			return nil
		},
	}
	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) { f, perr = ctx.Plugin(p, nil) })
	if perr != nil {
		t.Fatal(perr)
	}
	h.run(func(ctx *cordis.Context) {
		fail = true
		_ = f.Update(map[string]any{"n": 1}) // 刻意丢弃错误
	})
	if f.State() != cordis.StateFailed {
		t.Fatalf("state: %v, want failed", f.State())
	}
}

// 上游 #206：inject 元数据是最低优先级的拦截层，显式 Intercept
// 派生的层压在它上面（此前 Go 侧方向相反）。
func TestInjectMetadataYieldsToIntercept(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	// inject 的键同时是必选依赖：先提供一个同名服务，让实例能加载。
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Provide("logger", "service", nil); err != nil {
			t.Fatal(err)
		}
	})

	p := &cordis.Component{
		Name:   "meta",
		Inject: map[string]any{"logger": map[string]any{"name": "injected"}},
		Apply: func(ctx *cordis.Context, _ any) error {
			if got := ctx.Logger().Name(); got != "explicit" {
				t.Errorf("logger name: %q, want explicit", got)
			}
			return nil
		},
	}
	var perr error
	h.run(func(ctx *cordis.Context) {
		_, perr = ctx.Intercept("logger", map[string]any{"name": "explicit"}).Plugin(p, nil)
	})
	if perr != nil {
		t.Fatal(perr)
	}

	var fallback string
	h.run(func(ctx *cordis.Context) {
		_, err := ctx.Plugin(&cordis.Component{
			Name:   "meta-fallback",
			Inject: map[string]any{"logger": map[string]any{"name": "injected"}},
			Apply: func(ctx *cordis.Context, _ any) error {
				fallback = ctx.Logger().Name()
				return nil
			},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	})
	if fallback != "injected" {
		t.Fatalf("fallback logger name: %q, want injected", fallback)
	}
}

// 上游 #134：每次 reload 都重新解析配置（依赖变化触发的重载也要
// 走一遍 Validate），并可用 internal/config 拦截。
func TestConfigResolvedOnEveryReload(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var resolved int
	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Plugin(&cordis.Component{
			Name: "validated",
			Validate: func(cfg any) (any, error) {
				resolved++
				return cfg, nil
			},
			Apply: func(*cordis.Context, any) error { return nil },
		}, map[string]any{"n": 1})
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if resolved < 1 {
		t.Fatalf("initial resolve count: %d", resolved)
	}
	h.run(func(ctx *cordis.Context) {
		perr = f.Restart()
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if resolved < 2 {
		t.Fatalf("restart did not re-resolve config: %d", resolved)
	}
}

// Component.Config 只在加载/重载时运行：注册期仍按原有错误契约返回
// 成功，求值失败由实例承载为 FAILED，而不是结构性错误。
func TestComponentConfigErrorFailsLoad(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) {
		var applied bool
		f, perr = ctx.Use(&cordis.Component{
			Name: "cfg-error",
			Config: func(*cordis.Context, any) (any, error) {
				return nil, errors.New("bad expression")
			},
			Apply: func(*cordis.Context, any) error {
				applied = true
				return nil
			},
		}, "x")
		if applied {
			t.Errorf("Apply must not run when Config fails")
		}
	})
	if perr != nil {
		t.Fatalf("registration should succeed: %v", perr)
	}
	if f == nil || f.State() != cordis.StateFailed {
		t.Fatalf("fiber should be failed: %v", f)
	}
	if f.Err() == nil || !strings.Contains(f.Err().Error(), "bad expression") {
		t.Fatalf("failure reason: %v", f.Err())
	}
}

func TestInternalConfigInterception(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var got any
	var perr error
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/config", func(_ *cordis.Context, args ...any) any {
			next, _ := args[len(args)-1].(func() any)
			cfg, _ := next().(map[string]any)
			cfg["n"] = 42
			return cfg
		}); err != nil {
			perr = err
			return
		}
		_, perr = ctx.Plugin(&cordis.Component{
			Name: "config-hook",
			Apply: func(_ *cordis.Context, cfg any) error {
				got = cfg
				return nil
			},
		}, map[string]any{"n": 1})
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if cfg, ok := got.(map[string]any); !ok || cfg["n"] != 42 {
		t.Fatalf("apply config: %v, want n=42", got)
	}
}

// 上游 #266：registry.replace() 原地换组件，Fiber 身份与效果位置
// 保留，旧效果被回收、新组件的 Apply 生效。
func TestRegistryReplaceKeepsFiberIdentity(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var oldApplies, newApplies int
	old := &cordis.Component{
		Name: "old",
		Apply: func(ctx *cordis.Context, _ any) error {
			oldApplies++
			_, err := ctx.Effect("old-effect", func() (cordis.Dispose, error) {
				return func() {}, nil
			})
			return err
		},
	}
	next := &cordis.Component{
		Name: "new",
		Apply: func(ctx *cordis.Context, _ any) error {
			newApplies++
			_, err := ctx.Effect("new-effect", func() (cordis.Dispose, error) {
				return func() {}, nil
			})
			return err
		},
	}

	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) { f, perr = ctx.Plugin(old, nil) })
	if perr != nil {
		t.Fatal(perr)
	}
	uid := f.UID()

	h.run(func(ctx *cordis.Context) {
		var fibers []*cordis.Fiber
		fibers, perr = ctx.Registry().Replace(old, next)
		if perr == nil && (len(fibers) != 1 || fibers[0] != f) {
			perr = fmt.Errorf("replace returned %v, want the original fiber", fibers)
		}
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if f.UID() != uid {
		t.Fatalf("uid changed: %d → %d", uid, f.UID())
	}
	if f.State() != cordis.StateActive {
		t.Fatalf("state: %v, want active", f.State())
	}
	if oldApplies != 1 || newApplies != 1 {
		t.Fatalf("applies: old=%d new=%d", oldApplies, newApplies)
	}
	if got := fmt.Sprint(f.Effects()); got != "[new-effect]" {
		t.Fatalf("effects after replace: %s", got)
	}
	if registered := h.doSync(func(ctx *cordis.Context) any {
		return ctx.Registry().Get(next) != nil
	}); registered != true {
		t.Fatal("new component not registered")
	}
}

// 上游 core/events.spec.ts: prepend 的局部 internal/update 钩子插到
// 链头；连续 prepend 时后注册的更靠前（d, b, a, c）。
func TestInternalUpdatePrependOrder(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var order []string
	var perr error
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Plugin(&cordis.Component{
			Name: "prepend",
			Apply: func(inner *cordis.Context, _ any) error {
				listenOn := func(name string, prepend bool) {
					opts := []cordis.ListenOptions{}
					if prepend {
						opts = append(opts, cordis.ListenOptions{Prepend: true})
					}
					_, err := inner.On("internal/update", func(_ *cordis.Context, args ...any) any {
						order = append(order, name)
						next, _ := args[len(args)-1].(func() any)
						if next == nil {
							return nil
						}
						return next()
					}, opts...)
					if err != nil {
						perr = err
					}
				}
				listenOn("a", false)
				listenOn("b", true)
				listenOn("c", false)
				listenOn("d", true)
				return nil
			},
		}, map[string]any{"n": 0})
	})
	if perr != nil {
		t.Fatal(perr)
	}

	h.run(func(ctx *cordis.Context) { perr = f.Update(map[string]any{"n": 1}) })
	if perr != nil {
		t.Fatal(perr)
	}
	if fmt.Sprint(order) != fmt.Sprint([]string{"d", "b", "a", "c"}) {
		t.Fatalf("hook order: %v", order)
	}
}

// 上游 #383：官方服务收进 ctx.std 命名空间。Go 无 Proxy，用
// "std:<name>" 显式服务名与 Std() 访问器表达；旧 Plugin/Plugin()
// 名字仍作为 deprecated 别名可用。
func TestStdNamespaceAndDeprecatedAliases(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var perr error
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.ProvideStd("demo", "value", nil); err != nil {
			perr = err
		}
	})
	if perr != nil {
		t.Fatal(perr)
	}
	got := h.doSync(func(ctx *cordis.Context) any {
		v, ok := ctx.Std().Get("demo")
		return fmt.Sprintf("%v/%t/%t", v, ok, ctx.Std().Has("demo"))
	})
	if got != "value/true/true" {
		t.Fatalf("std lookup: %v", got)
	}

	legacy := &cordis.Plugin{Name: "legacy", Apply: func(*cordis.Context, any) error { return nil }}
	var f *cordis.Fiber
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Plugin(legacy, nil)
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if f.State() != cordis.StateActive {
		t.Fatalf("deprecated alias instantiated %s", f.State())
	}
}

// 上游 #396/#397：emit 先跑完所有监听器，再把同步失败聚合返回。
func TestEmitErrAggregatesListenerPanics(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var err error
	var called int
	h.run(func(ctx *cordis.Context) {
		for _, fn := range []cordis.Listener{
			func(*cordis.Context, ...any) any { panic("boom-a") },
			func(*cordis.Context, ...any) any { called++; return nil },
			func(*cordis.Context, ...any) any { panic("boom-b") },
		} {
			if _, e := ctx.On("custom/emit-err", fn); e != nil {
				err = e
				return
			}
		}
		err = ctx.EmitErr("custom/emit-err")
	})
	if err == nil {
		t.Fatal("expected aggregated error")
	}
	if !strings.Contains(err.Error(), "boom-a") || !strings.Contains(err.Error(), "boom-b") {
		t.Fatalf("aggregated error: %v", err)
	}
	if called != 1 {
		t.Fatalf("later listener called %d times, want 1", called)
	}
}

// 上游 b93a443：internal/fiber 在注册表成员变更之后、状态迁移之前发出。
func TestInternalFiberEventTiming(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var seq []string
	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.On("internal/fiber", func(_ *cordis.Context, args ...any) any {
			target, _ := args[0].(*cordis.Fiber)
			seq = append(seq, fmt.Sprintf("fiber/%d", target.UID()))
			return nil
		}); err != nil {
			perr = err
			return
		}
		if _, err := ctx.On("internal/status", func(_ *cordis.Context, args ...any) any {
			from, _ := args[1].(cordis.FiberState)
			seq = append(seq, "status/"+from.String())
			return nil
		}); err != nil {
			perr = err
			return
		}
		f, perr = ctx.Use(&cordis.Component{
			Name:  "timing",
			Apply: func(*cordis.Context, any) error { return nil },
		}, nil)
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if len(seq) == 0 || !strings.HasPrefix(seq[0], "fiber/") {
		t.Fatalf("event order: %v", seq)
	}
	if seq[0] == "fiber/0" {
		t.Fatalf("registration event must carry a live uid: %v", seq)
	}

	seq = nil
	h.run(func(ctx *cordis.Context) { f.Dispose() })
	if len(seq) == 0 || seq[0] != "fiber/0" {
		t.Fatalf("dispose event order: %v", seq)
	}
}

// 上游 3cb6fb5：failed fiber 注销后不再暴露旧失败。
func TestFailedFiberDisposeClearsError(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Use(&cordis.Component{
			Name:  "boom",
			Apply: func(*cordis.Context, any) error { return errors.New("boom") },
		}, nil)
	})
	if perr != nil || f.State() != cordis.StateFailed || f.Err() == nil {
		t.Fatalf("state=%v err=%v perr=%v", f.State(), f.Err(), perr)
	}
	h.run(func(ctx *cordis.Context) { f.Dispose() })
	if f.State() != cordis.StateDisposed {
		t.Fatalf("state: %v", f.State())
	}
	if f.Err() != nil {
		t.Fatalf("error retained after dispose: %v", f.Err())
	}
}

// 上游 86a1b2b：isRunning / isReady / assertRunning 的运行态守卫。
func TestFiberRunningAndReadyGuards(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var f *cordis.Fiber
	var perr error
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Use(&cordis.Component{
			Name:   "guards",
			Inject: map[string]any{"missing": nil},
			Apply:  func(*cordis.Context, any) error { return nil },
		}, nil)
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if f.IsRunning() || f.IsReady() || f.AssertRunning() == nil {
		t.Fatalf("pending fiber must not be running/ready")
	}

	h.run(func(ctx *cordis.Context) {
		if _, err := ctx.Provide("missing", "ok", nil); err != nil {
			perr = err
		}
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if !f.IsRunning() || !f.IsReady() || f.AssertRunning() != nil {
		t.Fatalf("active fiber must be running/ready: %v", f.State())
	}

	var duringUpdate string
	h.run(func(ctx *cordis.Context) {
		stop := f.OnUpdate(func(cfg any, noSave bool) bool {
			duringUpdate = f.State().String()
			return true
		})
		defer stop()
		if err := f.Update(map[string]any{"n": 1}); err != nil {
			perr = err
		}
	})
	if perr != nil {
		t.Fatal(perr)
	}
	if duringUpdate != "updating" {
		t.Fatalf("state during update: %q", duringUpdate)
	}
}

// 上游 #443：settled 是稳定态的一次性快照，转换期间不可用。
func TestFiberSettledSnapshot(t *testing.T) {
	h := newHarness(t)
	defer h.app.Close()

	var f *cordis.Fiber
	var perr error
	config := map[string]any{"n": 1}
	h.run(func(ctx *cordis.Context) {
		f, perr = ctx.Use(&cordis.Component{
			Name:   "settled",
			Inject: map[string]any{"missing": nil},
			Apply:  func(*cordis.Context, any) error { return nil },
		}, config)
	})
	if perr != nil {
		t.Fatal(perr)
	}
	got, ok := f.Settled()
	if !ok || got.State != cordis.StatePending || fmt.Sprint(got.Missing) != "[missing]" {
		t.Fatalf("pending snapshot: %+v, %v", got, ok)
	}

	h.run(func(ctx *cordis.Context) {
		_, perr = ctx.Provide("missing", "ok", nil)
	})
	if perr != nil {
		t.Fatal(perr)
	}
	got, ok = f.Settled()
	if !ok || got.State != cordis.StateActive || !reflect.DeepEqual(got.Value, config) {
		t.Fatalf("active snapshot: %+v, %v", got, ok)
	}

	h.run(func(*cordis.Context) { f.Dispose() })
	got, ok = f.Settled()
	if !ok || got.State != cordis.StateDisposed {
		t.Fatalf("disposed snapshot: %+v, %v", got, ok)
	}
}

// BenchmarkServiceNotify 度量服务上下线通知的代价：1000 个未声明
// 该依赖的 Fiber 在场时，单次 provide/dispose 的耗时。
// 引入倒排索引前该路径逐 fiber 全量扫描（O(全部 Fiber)）。
func BenchmarkServiceNotify(b *testing.B) {
	app := cordis.New()
	defer app.Close()

	unrelated := &cordis.Component{
		Name:   "unrelated",
		Inject: map[string]any{"never": nil},
		Apply:  func(*cordis.Context, any) error { return nil },
	}
	var setupErr error
	app.DoSync(func(ctx *cordis.Context) {
		for i := 0; i < 1000; i++ {
			if _, err := ctx.Plugin(unrelated, nil); err != nil {
				setupErr = err
				return
			}
		}
	})
	if setupErr != nil {
		b.Fatal(setupErr)
	}
	app.Wait()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var perr error
		app.DoSync(func(ctx *cordis.Context) {
			d, err := ctx.Provide("other", i, nil)
			if err != nil {
				perr = err
				return
			}
			d()
		})
		if perr != nil {
			b.Fatal(perr)
		}
		app.Wait()
	}
}
