package cordis

import (
	"fmt"
	"sort"
)

// isolateKey 协效应存储的隔离域键：同名服务在不同 realm 中互不可见。
type isolateKey struct {
	name  string
	realm string
}

// epoch 是 Fiber 的目标视图标识（对应官方实现的 runner.epoch）。
//
//   - inactive：依赖未满足（或组件已注销），目标为卸载态；
//   - 非 inactive：deps 按依赖名升序记录各依赖实现所属 Fiber 的 uid，
//     依赖集合发生任何替换都会得到不同的 epoch，从而触发
//     「先卸载旧实例、再加载新实例」的惯性转换链。
type epoch struct {
	inactive bool
	deps     []int
	revision uint64 // restart / replace 递增，保证「依赖未变也要重载」
}

func (e epoch) equal(o epoch) bool {
	if e.inactive != o.inactive || e.revision != o.revision || len(e.deps) != len(o.deps) {
		return false
	}
	for i, v := range e.deps {
		if v != o.deps[i] {
			return false
		}
	}
	return true
}

var inactiveEpoch = epoch{inactive: true}

// localUpdateHook 一个 fiber 局部 internal/update 钩子。
// 以指针保存：注销时按指针摘除（函数值不可比较）。
type localUpdateHook struct {
	fn      Listener
	prepend bool // ListenOptions{Prepend: true}：插到局部链头部
	// removed 与事件 hook 同理：分发走快照，执行前须复查注销标志。
	removed bool
}

// Fiber 是组件的运行时实例（论文 §4 的 component instance）：
// 持有效果追踪表（disposables）、依赖快照（deps）、对外可见服务表
// （store）以及由 epoch 驱动的 reload/unload 惯性状态机。
//
// 状态机模型：epoch 变化并不立即执行转换，而是将 pump 任务投递到
// 调度器。pump 执行时按「最新 epoch」决定加载或卸载，转换完成后
// 若 epoch 又变（同步代码在转换期间再次改变目标视图）则继续追逐，
// 直到现状与目标一致——这与官方实现的 inertia 链（reload/unload
// 相互链式触发）完全等价。
type Fiber struct {
	app       *App
	uid       int
	parent    *Context
	ctx       *Context
	config    any // 最近一次已解析的配置（供 Config() 与监听器读取）
	rawConfig any // 声明的原始配置；每次 reload 都重新解析它
	runtime   *Runtime
	inject    map[string]any
	deps      map[string]*impl // 当前满足的依赖（对应 _store）
	store     map[string]*impl // 对外可见服务快照；nil 表示未加载
	// meta 是 inject 声明里的非 nil 配置（对应官方 fiber.inject 元数据）。
	// 它只作为 InterceptOf 的**最远一层**：intercept 链上的同名键
	// 优先覆盖它（上游 #206），不再写进上下文的 intercepts 层。
	meta        map[string]any
	disposables *disposableList
	// localUpdates 是注册在**本 fiber** 上的 internal/update 钩子
	// （注册序）。刻意不随卸载回收：Update 之后钩子仍须存活，否则
	// 宿主注册的配置回写钩子会在第一次热重载后就消失。随 fiber
	// 注销清空（见 Registry 的注销步骤）。
	localUpdates []*localUpdateHook
	dispose      Dispose // 注销本 fiber 的清理函数（plugin 注册时生成）
	unregister   func()  // 从当前 Runtime 摘除自己；Replace 后指向新 Runtime

	err         error
	ep          epoch
	loadedEpoch epoch  // 当前已加载实例对应的目标视图
	forceReload bool   // Update 触发的强制卸载-重载
	updating    bool   // Update 链执行中：对外呈现 StateUpdating
	revision    uint64 // 每次 restart / replace 递增（对应官方 epoch 的 revision）
	state       FiberState
	disposed    bool
	pumping     bool
	pumpQueued  bool
	pending     []disposeStep // 卸载中尚未执行的撤销步骤
	watchers    []func()      // 稳定性等待者
}

func newRootFiber(ctx *Context) *Fiber {
	return &Fiber{
		app:         ctx.app,
		ctx:         ctx,
		inject:      map[string]any{},
		deps:        map[string]*impl{},
		store:       map[string]*impl{},
		disposables: newDisposableList(),
		ep:          epoch{},
		state:       StateActive,
	}
}

func newFiber(parent *Context, config any, inject map[string]any, rt *Runtime) *Fiber {
	app := parent.app
	f := &Fiber{
		app:         app,
		uid:         app.root.registry.nextUID(),
		parent:      parent,
		config:      config,
		rawConfig:   config,
		runtime:     rt,
		inject:      inject,
		deps:        map[string]*impl{},
		disposables: newDisposableList(),
		ep:          inactiveEpoch,
	}
	for name, cfg := range inject {
		if cfg == nil {
			continue
		}
		if f.meta == nil {
			f.meta = make(map[string]any)
		}
		f.meta[name] = cfg
	}
	f.ctx = parent.extend(f, nil, nil)
	for name := range inject {
		f.checkImpl(name)
	}
	// 依赖倒排索引在此登记（而非更早）：保证索引中只出现构造完成
	// 的 fiber，且与注册表注销路径上的 untrack 一一对应。
	// 登记时机不影响依赖解析——调用方随后会执行 refresh 推导 epoch。
	app.root.reflect.track(f)
	return f
}

// State 返回当前生命周期状态。Update 链执行期间，ACTIVE 对外呈现
// 为 StateUpdating（对应官方 FiberState.UPDATING），服务仍然可见。
func (f *Fiber) State() FiberState {
	if f.updating && f.state == StateActive {
		return StateUpdating
	}
	return f.state
}

// IsRunning 报告实例是否处于运行态（loading / active / updating）。
func (f *Fiber) IsRunning() bool {
	if f.disposed || f.uid == 0 {
		return false
	}
	switch f.State() {
	case StateLoading, StateActive, StateUpdating:
		return true
	}
	return false
}

// IsReady 报告实例是否正在提供服务（active / updating）。
func (f *Fiber) IsReady() bool {
	s := f.State()
	return s == StateActive || s == StateUpdating
}

// AssertRunning 在非运行态返回 ErrInactiveEffect，供 Effect / On /
// Use 等注册入口复用（对应官方 fiber.assertRunning()）。
func (f *Fiber) AssertRunning() error {
	if !f.IsRunning() {
		return fmt.Errorf("%w (fiber %s, %s)", ErrInactiveEffect, f.name(), f.State())
	}
	return nil
}

// Settled 返回稳定态快照；加载、卸载与更新转换期间 ok=false。
// 对应官方 `fiber.settled`：ACTIVE 给出已解析配置，FAILED 给出错误，
// PENDING 列出当前缺失的必选依赖，DISPOSED 不再带附加信息。
func (f *Fiber) Settled() (Settled, bool) {
	s := f.State()
	switch s {
	case StateActive:
		return Settled{State: s, Value: f.config}, true
	case StateFailed:
		return Settled{State: s, Err: f.err}, true
	case StatePending:
		missing := make([]string, 0, len(f.inject))
		for name := range f.inject {
			if _, ok := f.deps[name]; !ok {
				missing = append(missing, name)
			}
		}
		sort.Strings(missing)
		return Settled{State: s, Missing: missing}, true
	case StateDisposed:
		return Settled{State: s}, true
	default:
		return Settled{}, false
	}
}

// Err 返回组件执行失败的原因（未失败为 nil）。
func (f *Fiber) Err() error { return f.err }

// Config 返回已解析的组件配置。
func (f *Fiber) Config() any { return f.config }

// UID 返回实例编号（已注销时为 0）。
func (f *Fiber) UID() int { return f.uid }

// Effects 返回当前仍生效的效果标签，按**注册序**（撤销时按此序的
// 逆序执行）。用于自省与排障：例如断言"注销后不该残留效果"。
//
// 与官方 getEffects() 的差别：官方返回带 children 的效果树，因为它
// 的生成器效果会为每个 yield 建立子效果对象；Go 的增量效果只登记
// 一批普通撤销动作，没有可挂靠的父节点，这里给出平铺的标签列表。
func (f *Fiber) Effects() []string {
	return f.disposables.labelList()
}

// Restart 走一遍完整的卸载-重载循环：不换配置、不清错误
// （对应官方 fiber.restart()）。配置热更新用 Update，它在此基础上
// 先替换配置并清除错误状态。
//
// 失败的 Fiber 目标视图被冻结（P1 已钉住该语义），因此 Restart 对
// 处于 failed 的实例没有任何作用——只有 Update 能让它恢复。
func (f *Fiber) Restart() error {
	if err := f.assertActive(); err != nil {
		return err
	}
	f.restart()
	return nil
}

// Dispose 将本实例从父上下文注销：先冻结 epoch 目标，
// 待效果完全回收后终结生命周期。
func (f *Fiber) Dispose() {
	if f.dispose != nil {
		f.dispose()
	}
}

func (f *Fiber) name() string {
	for cur := f; cur != nil; cur = cur.parent.fiber {
		if cur.runtime != nil && cur.runtime.plugin.Name != "" {
			return cur.runtime.plugin.Name
		}
		if cur.parent == nil {
			break
		}
	}
	return "root"
}

func (f *Fiber) assertActive() error {
	if f.disposed {
		return fmt.Errorf("%w (fiber %s)", ErrInactiveEffect, f.name())
	}
	return nil
}

// ---------------------------------------------------------------------------
// 状态机
// ---------------------------------------------------------------------------

func (f *Fiber) setEpoch(next epoch) {
	if next.equal(f.ep) {
		return
	}
	// 失败的 fiber 冻结目标视图，只能通过 Update 清除错误后重启。
	if f.err != nil {
		return
	}
	f.ep = next
	if f.pumping {
		// pump 循环会看到最新 epoch 并继续追逐。
		return
	}
	f.requestPump()
}

func (f *Fiber) requestPump() {
	if f.pumping || f.pumpQueued {
		return
	}
	f.pumpQueued = true
	f.app.sched.post(func() {
		f.pumpQueued = false
		f.pump()
	})
}

// pump 驱动 fiber 向最新 epoch 收敛。可重入安全：
// 已在 pump 中时直接返回（由循环自行追逐）。
func (f *Fiber) pump() {
	if f.pumping {
		return
	}
	f.pumping = true
	defer func() {
		f.pumping = false
		f.settle()
	}()
	for f.step() {
	}
}

func (f *Fiber) step() bool {
	if f.pending != nil {
		// 卸载进行中（可能挂起等待依赖者下线），由 watcher 链驱动。
		return false
	}
	if f.ep.inactive || f.err != nil {
		if f.store == nil {
			return false // 已卸载干净，稳定
		}
		f.doUnload()
		return f.pending == nil // 同步完成则继续追逐，否则等 watcher
	}
	if f.store != nil {
		if f.ep.equal(f.loadedEpoch) && !f.forceReload {
			return false // 已加载且目标未变，稳定
		}
		// 目标视图替换（依赖实现变化）或 Update 强制重载：
		// 先按 LIFO 回收旧实例，再加载新实例。
		f.doUnload()
		return f.pending == nil
	}
	f.doLoad()
	return true // 重新评估（失败或 epoch 又变则继续卸载）
}

func (f *Fiber) doLoad() {
	f.setState(StateLoading)
	// 捕获加载时刻的目标视图：execute 期间依赖可能再次变化
	//（如组件提供的服务满足了自身依赖），加载完成后由
	// step 重新比对并追逐到最新目标。
	ep := f.ep
	f.store = make(map[string]*impl, len(f.deps)+2)
	for k, v := range f.deps {
		f.store[k] = v
	}
	if err := f.execute(); err != nil {
		f.ctx.Logger().Error("apply failed: %v", err)
		f.err = err
		// 直接改写 epoch（不经 setEpoch），失败后走卸载路径。
		f.ep = inactiveEpoch
	} else {
		f.loadedEpoch = ep
		f.forceReload = false
		// 对应官方 _reload 末尾的 _updateState(() => {})：
		// 依 (disposed, err, epoch) 推导状态。LOADING → ACTIVE 的
		// 跨越会触发 notifyOwn——加载期间 provide 的服务
		// 正是在此刻向依赖者发布。
		f.setState(f.deriveState())
	}
}

// evalConfig 在实例上下文中求值声明的原始配置，对应官方 use() 的
// config(config, resolve) 选项。它在 Validate 之前执行，且每次加载与
// 重载都会重跑——因此可安全读取本实例已解析的依赖与 spec 服务。
func (f *Fiber) evalConfig(raw any) (any, error) {
	if f.runtime != nil && f.runtime.plugin.Config != nil {
		return f.runtime.plugin.Config(f.ctx, raw)
	}
	return raw, nil
}

// resolve 按本次加载重新解析配置：先走 internal/config 链，链尾
// 依次执行 Component.Config 与 Component.Validate。上游 #134 起每次
// reload 都重新解析，因此依赖变化触发的重载也会再次求值/校验，
// 并可被 internal/config 拦截。
func (f *Fiber) resolve() (any, error) { return f.resolveWith(true) }

// resolveRegistration 仅用于注册期的错误契约：此时依赖尚未加载，
// Component.Config（可能读取已解析的依赖）不能运行，但 internal/config
// 与 Validate 仍需执行，以便尽早报出结构性配置错误。
func (f *Fiber) resolveRegistration() (any, error) { return f.resolveWith(false) }

func (f *Fiber) resolveWith(evaluate bool) (any, error) {
	var resolveErr error
	cfg := f.ctx.Waterfall("internal/config", func() any {
		raw := f.rawConfig
		if evaluate {
			var err error
			raw, err = f.evalConfig(raw)
			if err != nil {
				resolveErr = err
				return nil
			}
		}
		resolved, err := resolveConfig(f.runtime.plugin, raw)
		if err != nil {
			resolveErr = err
			return nil
		}
		return resolved
	}, f)
	if resolveErr != nil {
		return nil, resolveErr
	}
	return cfg, nil
}

func (f *Fiber) execute() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("plugin %s apply panic: %v", f.name(), r)
		}
	}()
	cfg, err := f.resolve()
	if err != nil {
		return err
	}
	f.config = cfg
	return f.runtime.plugin.Apply(f.ctx, cfg)
}

func (f *Fiber) doUnload() {
	f.setState(StateUnloading)
	f.pending = f.disposables.clear()
	f.drain()
}

// drain 逐个执行撤销步骤。步骤带 wait 时挂起，
// 待其回调 then 后继续。
func (f *Fiber) drain() {
	if len(f.pending) == 0 {
		f.finishUnload()
		return
	}
	st := f.pending[0]
	f.pending = f.pending[1:]
	st.invoke(f.drain)
}

func (f *Fiber) finishUnload() {
	f.pending = nil
	f.store = nil
	f.setState(f.deriveState())
	f.settle()
	f.pump() // 追逐：卸载期间 epoch 可能已再次改变
}

func (f *Fiber) deriveState() FiberState {
	if f.disposed {
		return StateDisposed
	}
	if f.err != nil {
		return StateFailed
	}
	if f.ep.inactive {
		return StatePending
	}
	if f.store != nil {
		return StateActive
	}
	// 卸载刚完成而目标视图仍为加载态：即将重载。
	return StateLoading
}

// setState 发布状态变化。跨越 ACTIVE 边界时，本 fiber
// 提供的所有服务都触发一次通知——这正是依赖者感知
// 「提供者上下线」的机制。
func (f *Fiber) setState(s FiberState) {
	old := f.state
	if old == s {
		return
	}
	f.state = s
	f.app.root.events.Emit(f.ctx, "internal/status", f, old)
	if (old == StateActive) != (s == StateActive) {
		f.app.root.reflect.notifyOwn(f)
	}
}

func (f *Fiber) stable() bool {
	return !f.pumping && !f.pumpQueued && f.pending == nil && f.matches()
}

func (f *Fiber) matches() bool {
	if f.ep.inactive || f.err != nil {
		return f.store == nil
	}
	return f.store != nil
}

func (f *Fiber) settle() {
	if !f.stable() {
		return
	}
	ws := f.watchers
	f.watchers = nil
	for _, w := range ws {
		w()
	}
}

func (f *Fiber) whenStable(cb func()) {
	if f.stable() {
		cb()
		return
	}
	f.watchers = append(f.watchers, cb)
}

// ---------------------------------------------------------------------------
// 依赖解析（协效应）
// ---------------------------------------------------------------------------

// checkImpl 依据当前隔离域重新解析依赖 name：
// 仅接受处于 ACTIVE 状态且通过 check 校验的实现。
func (f *Fiber) checkImpl(name string) {
	r := f.app.root.reflect
	im := r.getImpl(f.ctx, name, true)
	if im == nil {
		delete(f.deps, name)
		return
	}
	if im.check != nil {
		if !f.safeCheck(im) {
			delete(f.deps, name)
			return
		}
	}
	f.deps[name] = im
}

func (f *Fiber) safeCheck(im *impl) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			f.ctx.Logger().Error("service %q check panic: %v", im.name, r)
			ok = false
		}
	}()
	return im.check()
}

// refresh 依据依赖满足情况推导目标 epoch。
func (f *Fiber) refresh() {
	if len(f.inject) == 0 {
		f.setEpoch(epoch{revision: f.revision})
		return
	}
	names := make([]string, 0, len(f.inject))
	for name := range f.inject {
		names = append(names, name)
	}
	sort.Strings(names)
	ep := epoch{deps: make([]int, 0, len(names)), revision: f.revision}
	for _, name := range names {
		im, ok := f.deps[name]
		if !ok {
			ep = inactiveEpoch
			break
		}
		ep.deps = append(ep.deps, im.fiber.uid)
	}
	f.setEpoch(ep)
}

// ---------------------------------------------------------------------------
// 效果（revertible effects）
// ---------------------------------------------------------------------------

// Effect 执行 execute 并把其返回的清理函数绑定到当前 fiber：
// fiber 卸载时按 LIFO 逆序自动调用，也可提前手动调用。
//
// execute 出错时**先回收它已经产生的清理动作**再返回错误——与上面对
// EffectIter 的处理同理：此时效果尚未登记进 fiber 的撤销链，丢掉就
// 再无人认领（官方实现同样是 catch → dispose() → throw）。
func (f *Fiber) Effect(label string, execute func() (Dispose, error)) (Dispose, error) {
	return f.effectStep(label, func() (disposeStep, error) {
		d, err := execute()
		if err != nil {
			if d != nil {
				f.safeDispose(label, d)
			}
			return disposeStep{}, err
		}
		if d == nil {
			return disposeStep{}, nil
		}
		return disposeStep{run: func() { f.safeDispose(label, d) }}, nil
	})
}

// EffectIter 增量效果：iter 通过 yield 依次登记多个清理函数，
// 全部按 LIFO 逆序撤销。对应官方实现的 generator effect 形态。
//
// iter 中途 panic 时，**已 yield 的部分立即逆序回收**，panic 继续
// 向上抛（官方实现对生成器抛错的同一处理：`catch { dispose(); throw }`）。
// 不这样做的话，那些已经生效的副作用就再也无人认领——effectStep
// 尚未登记它们，fiber 的撤销链里根本没有它们的位置。
func (f *Fiber) EffectIter(label string, iter func(yield func(Dispose))) Dispose {
	d, _ := f.effectStep(label, func() (disposeStep, error) {
		var disposables []Dispose
		failed := true
		defer func() {
			if !failed {
				return
			}
			for i := len(disposables) - 1; i >= 0; i-- {
				f.safeDispose(label, disposables[i])
			}
		}()
		iter(func(d Dispose) {
			if d != nil {
				disposables = append(disposables, d)
			}
		})
		failed = false
		if len(disposables) == 0 {
			return disposeStep{}, nil
		}
		return disposeStep{run: func() {
			for i := len(disposables) - 1; i >= 0; i-- {
				f.safeDispose(label, disposables[i])
			}
		}}, nil
	})
	return d
}

// effectStep 底层效果原语：execute 返回两阶段清理步骤
// （run 执行撤销，wait 可选地将完成时机推迟到异步条件满足）。
func (f *Fiber) effectStep(label string, execute func() (disposeStep, error)) (Dispose, error) {
	if err := f.assertActive(); err != nil {
		return nil, err
	}
	step, err := execute()
	if err != nil {
		if step.run != nil || step.wait != nil {
			step.invoke(func() {})
		}
		return nil, err
	}
	var done bool
	var remove func()
	remove = f.disposables.push(disposeStep{
		run: func() {
			if done {
				return
			}
			done = true
			if step.run != nil {
				step.run()
			}
		},
		wait: func(then func()) {
			if step.wait == nil {
				then()
				return
			}
			step.wait(then)
		},
	}, label)
	return func() {
		if done {
			return
		}
		done = true
		remove()
		step.invoke(func() {})
	}, nil
}

// safeDispose 执行撤销且不让 panic 波及其余清理：撤销失败是
// 环境残留（端口未释放、连接未关闭）的第一现场，因此一律记日志。
// 单次失败不阻断剩余的撤销步骤。
func (f *Fiber) safeDispose(label string, d Dispose) {
	if d == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			f.ctx.Logger().Error("effect %q dispose panic: %v", label, r)
		}
	}()
	d()
}

// ---------------------------------------------------------------------------
// 配置热更新
// ---------------------------------------------------------------------------

// OnUpdate 注册 fiber 局部的更新钩子（等价于在本 fiber 上注册一个
// 非 global 的 internal/update 监听器）：只在本实例 Update 时触发，
// 不会拦到同插件的其它实例。
//
// 钩子收到解析后的新配置与 noSave 标志（true 表示本次更新由宿主发起，
// 钩子不得把配置回写为持久化配置）；返回 false 表示已完全接管本次
// 更新——否决默认的「替换配置并重启」行为。Group 组件借此把更新
// 转发给子 entry 集合。
//
// 钩子链按注册序执行，任一枚返回 false 即终止其后全部钩子与默认行为。
func (f *Fiber) OnUpdate(hook func(config any, noSave bool) bool) Dispose {
	return f.addLocalUpdate(func(ctx *Context, args ...any) any {
		var (
			cfg    any
			noSave bool
			next   func() any
		)
		if len(args) > 0 {
			cfg = args[0]
		}
		if len(args) > 1 {
			noSave, _ = args[1].(bool)
		}
		if len(args) > 0 {
			next, _ = args[len(args)-1].(func() any)
		}
		if !hook(cfg, noSave) {
			return nil
		}
		if next == nil {
			return nil
		}
		return next()
	})
}

// addLocalUpdate 登记一个 fiber 局部 internal/update 监听器，
// 返回从链上摘除它的 Dispose（幂等）。
func (f *Fiber) addLocalUpdate(listener Listener, prepend ...bool) Dispose {
	h := &localUpdateHook{fn: listener}
	if len(prepend) > 0 {
		h.prepend = prepend[0]
	}
	if h.prepend {
		f.localUpdates = append([]*localUpdateHook{h}, f.localUpdates...)
	} else {
		f.localUpdates = append(f.localUpdates, h)
	}
	return func() {
		h.removed = true
		for i, cur := range f.localUpdates {
			if cur == h {
				f.localUpdates = append(f.localUpdates[:i], f.localUpdates[i+1:]...)
				return
			}
		}
	}
}

// Update 以新配置热重载组件：替换配置、清除错误、
// 走一遍完整的卸载-重载循环（论文 §5 的 HMR 机制）。
//
// config 先过一遍 Validate；随后分发 internal/update（洋葱链：
// 全局钩子 → 本 fiber 的局部钩子 → 默认重启），任一钩子不调用 next
// 即否决重启。noSave 为 true 表示本次更新由宿主（loader）发起，
// 钩子不应把新配置回写为持久化配置——对应官方实现的
// fiber.update(config, noSave)。
//
// 钩子链中的编程错误（next 重复调用）与 panic 都收敛为错误返回：
// Update 常在调度器任务内部被调用，让 panic 逃逸会击穿调度器
// goroutine。
func (f *Fiber) Update(config any, noSave ...bool) error {
	if err := f.assertActive(); err != nil {
		return err
	}
	cfg, err := f.evalConfig(config)
	if err != nil {
		return err
	}
	cfg, err = resolveConfig(f.runtime.plugin, cfg)
	if err != nil {
		return err
	}
	skip := len(noSave) > 0 && noSave[0]
	var hookErr error
	f.updating = true
	defer func() { f.updating = false }()
	func() {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			if err, ok := r.(error); ok {
				hookErr = fmt.Errorf("internal/update of %s: %w", f.name(), err)
				return
			}
			hookErr = fmt.Errorf("internal/update of %s: %v", f.name(), r)
		}()
		f.ctx.Waterfall("internal/update", func() any {
			f.rawConfig = config
			f.config = cfg
			f.err = nil
			f.restart()
			return nil
		}, cfg, skip)
	}()
	if hookErr != nil {
		f.ctx.Logger().Error("update: %v", hookErr)
	}
	return hookErr
}

func (f *Fiber) restart() {
	// 即使依赖集合未变，Update / Restart / Replace 也要求走一遍
	// 完整的卸载-重载循环：revision 递增使目标 epoch 必然不同。
	f.revision++
	f.forceReload = true
	f.setEpoch(inactiveEpoch)
	f.refresh()
}
