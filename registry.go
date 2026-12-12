package cordis

import "fmt"

// Runtime 同一 Plugin 的全部运行时实例集合。
// 注册表以 Plugin 指针为键（Go 中不可比较的函数无法作键，
// 以 Plugin 定义本身作为组件身份，等价于官方实现的
// 以插件回调函数为身份）。
type Runtime struct {
	plugin *Plugin
	fibers []*Fiber
	// index 把 Fiber 指针映射到其在 fibers 中的位置，使 remove 为 O(1)。
	// Runtime 以 Plugin 为键，单实例的 fibers 承载整个 App 内该插件
	// 的全部实例（insula 下单分片可达数千），线性扫描 + 整尾拼接曾
	// 是注销路径的主成本（ADR-0007 第 2 处退化）。
	index map[*Fiber]int
}

// Component 返回该 Runtime 对应的组件定义。
func (rt *Runtime) Component() *Component { return rt.plugin }

// Plugin 是 Component 的旧名。
// Deprecated: use Component.
func (rt *Runtime) Plugin() *Plugin { return rt.Component() }

// Name 返回插件名（官方实现 Runtime.name 的同义访问）。
func (rt *Runtime) Name() string {
	if rt.plugin == nil {
		return ""
	}
	return rt.plugin.Name
}

// Fibers 返回当前实例的快照。顺序**不是**注册序：remove 采用与末尾
// 交换的 O(1) 删除（见 remove 注释），读者只应关心成员而非次序。
func (rt *Runtime) Fibers() []*Fiber {
	return append([]*Fiber(nil), rt.fibers...)
}

func (rt *Runtime) add(f *Fiber) func() {
	if rt.index == nil {
		rt.index = make(map[*Fiber]int, len(rt.fibers)+1)
	}
	rt.index[f] = len(rt.fibers)
	rt.fibers = append(rt.fibers, f)
	return func() { rt.remove(f) }
}

func (rt *Runtime) remove(f *Fiber) {
	i, ok := rt.index[f]
	if !ok {
		return
	}
	delete(rt.index, f)
	last := len(rt.fibers) - 1
	if i != last {
		// 与末尾交换而非整尾复制：删除由 O(N) 降为 O(1)。
		// 顺序不再是插入序，但 fibers 的读者（settled 稳定性检查、
		// Registry.Delete 全量注销）都只关心成员而非次序。
		moved := rt.fibers[last]
		rt.fibers[i] = moved
		rt.index[moved] = i
	}
	rt.fibers[last] = nil
	rt.fibers = rt.fibers[:last]
}

// Registry 插件注册表：管理 Plugin → Runtime 映射，
// 提供 Plugin/Inject 两个实例化入口。
type Registry struct {
	ctx      *Context // 根上下文
	counter  int
	runtimes map[*Plugin]*Runtime
	aliases  map[*Plugin]*Plugin // 被 Replace 的旧组件 → 新组件
	order    []*Runtime          // 注册序，保证通知的确定性
}

func newRegistry(ctx *Context) *Registry {
	return &Registry{
		ctx:      ctx,
		runtimes: make(map[*Plugin]*Runtime),
		aliases:  make(map[*Plugin]*Plugin),
	}
}

func (r *Registry) nextUID() int {
	r.counter++
	return r.counter
}

// Size 返回已注册的 Runtime 数量。
func (r *Registry) Size() int { return len(r.runtimes) }

// Has 判断插件是否已注册。
func (r *Registry) Has(p *Component) bool {
	_, ok := r.runtimes[p]
	return ok
}

// Get 返回插件的 Runtime。
func (r *Registry) Get(p *Component) *Runtime { return r.runtimes[p] }

// Runtimes 按注册序返回全部 Runtime。
func (r *Registry) Runtimes() []*Runtime {
	return append([]*Runtime(nil), r.order...)
}

// Values 等价于 Runtimes()，与官方实现 `registry.values()` 同名。
func (r *Registry) Values() []*Runtime { return r.Runtimes() }

// Keys 按注册序返回全部已注册组件（官方 `registry.keys()` 的同义访问）。
func (r *Registry) Keys() []*Component {
	out := make([]*Component, 0, len(r.order))
	for _, rt := range r.order {
		out = append(out, rt.plugin)
	}
	return out
}

// RegistryItem 注册表的一项：`Plugin → Runtime` 配对。
type RegistryItem struct {
	Component *Component
	Runtime   *Runtime
}

// Entries 按注册序返回全部项（官方 `registry.entries()`）。
func (r *Registry) Entries() []RegistryItem {
	out := make([]RegistryItem, 0, len(r.order))
	for _, rt := range r.order {
		out = append(out, RegistryItem{Component: rt.plugin, Runtime: rt})
	}
	return out
}

// ForEach 按注册序遍历全部插件及其 Runtime（官方 `registry.forEach`）。
// 回调内不得增删注册表——遍历的是快照，修改会在下一轮才可见。
func (r *Registry) ForEach(fn func(comp *Component, rt *Runtime)) {
	for _, rt := range r.Runtimes() {
		fn(rt.plugin, rt)
	}
}

func resolveConfig(p *Plugin, config any) (any, error) {
	if p.Validate == nil {
		return config, nil
	}
	return p.Validate(config)
}

// Use 在 ctx 下实例化组件（对应官方 registry.use()）。
//
//  1. 创建 Fiber（PENDING），合并 inject 元数据到其上下文；
//  2. 以父 fiber 的效果注册——注册动作（入列、解析配置、
//     首次依赖评估）立即执行，注销动作（冻结 epoch、等待
//     效果完全回收）在父 fiber 卸载或手动 Dispose 时执行；
//  3. 依赖满足时由状态机自动驱动 LOADING → ACTIVE。
//
// 返回的 Fiber 可用于 Update 热重载与 Dispose 注销。
func (r *Registry) Use(ctx *Context, comp *Component, config any) (*Fiber, error) {
	return r.UseInject(ctx, comp, config, nil)
}

// UseInject 同 Use，但以 inject 覆盖组件声明的依赖表。
// loader 层据此实现入口级依赖声明（EntryOptions.Inject）。
// inject 为 nil 时沿用 Plugin.Inject。
//
// 返回值契约：
//   - (nil, err)：结构性失败（插件无效或父上下文已失活），
//     Fiber 从未创建/注册，调用方无需善后；
//   - (f, err)：配置校验失败——Fiber 已注册并处于 FAILED 状态
//     （错误同时经日志记录），可经 f.Update 修复或 f.Dispose 注销；
//   - (f, nil)：成功。
func (r *Registry) UseInject(ctx *Context, p *Component, config any, inject map[string]any) (*Fiber, error) {
	if p == nil || p.Apply == nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidComponent, "<nil>")
	}
	if err := ctx.fiber.assertActive(); err != nil {
		return nil, err
	}
	// Replace 之后旧组件身份继续可用，解析到接替者。
	if alias, ok := r.aliases[p]; ok {
		p = alias
	}
	rt := r.runtimes[p]
	if rt == nil {
		rt = &Runtime{plugin: p}
		r.runtimes[p] = rt
		r.order = append(r.order, rt)
	}
	if inject == nil {
		inject = make(map[string]any, len(p.Inject))
		for k, v := range p.Inject {
			inject[k] = v
		}
	}
	var cfgErr error
	f := newFiber(ctx, config, inject, rt)
	d, err := ctx.fiber.effectStep("ctx.plugin()", func() (disposeStep, error) {
		remove := rt.add(f)
		f.unregister = remove
		// 上游 b93a443：注册事件在注册表成员变更之后、状态迁移之前发出。
		// 旧名 internal/plugin 继续双发，供既有监听器平滑迁移。
		f.ctx.Emit("internal/fiber", f)
		f.ctx.Emit("internal/plugin", f)
		cfg, err := f.resolveRegistration()
		if err != nil {
			r.ctx.app.logger.Error("plugin %s config error: %v", p.Name, err)
			cfgErr = err
			f.err = err
			f.setState(StateFailed)
		} else {
			f.config = cfg
			f.refresh()
		}
		return disposeStep{
			run: func() {
				f.disposed = true
				f.uid = 0
				for _, h := range f.localUpdates {
					h.removed = true
				}
				f.localUpdates = nil     // 局部更新钩子随实例终结
				r.ctx.reflect.untrack(f) // 依赖倒排索引随实例注销
				active := f.runtime      // Replace 后可能是新 Runtime
				if active != nil && f.unregister != nil {
					f.unregister()
					// 事件须晚于成员摘除、早于 Runtime 从注册表移除：
					// loader 借此区分「自卸载」与「组件定义整体注销」。
					f.ctx.Emit("internal/fiber", f)
					f.ctx.Emit("internal/plugin", f)
					if len(active.fibers) == 0 && r.runtimes[active.plugin] == active {
						r.deleteRuntime(active.plugin)
					}
				}
				// 上游 3cb6fb5：失败在 dispose 时被清除。
				f.err = nil
				f.setEpoch(inactiveEpoch)
				if f.store == nil && f.pending == nil {
					f.setState(StateDisposed)
				}
			},
			wait: func(then func()) { f.whenStable(then) },
		}, nil
	})
	if err != nil {
		// 效果未注册（父上下文失活）：fiber 从未挂载，不可用。
		// 依赖倒排索引需一并回退，保证 track/untrack 配对。
		r.ctx.reflect.untrack(f)
		return nil, err
	}
	f.dispose = d
	return f, cfgErr
}

// Plugin 是 Use 的旧名。
// Deprecated: use Use.
func (r *Registry) Plugin(ctx *Context, p *Plugin, config any) (*Fiber, error) {
	return r.Use(ctx, p, config)
}

// PluginInject 是 UseInject 的旧名。
// Deprecated: use UseInject.
func (r *Registry) PluginInject(ctx *Context, p *Plugin, config any, inject map[string]any) (*Fiber, error) {
	return r.UseInject(ctx, p, config, inject)
}

// Replace 原地替换组件：保留已有 Fiber 的身份（uid）、位置与注册表
// 顺序，只换掉 Apply/Inject 并触发一次完整重载（对应官方
// registry.replace() 与 fiber._replace()）。
//
// 返回的 Fiber 就是被替换的那一批实例；旧组件身份仍可用于 Lookup，
// 会解析到接替者。若旧组件当前没有实例，返回空切片且不改注册表。
func (r *Registry) Replace(old, next *Component) ([]*Fiber, error) {
	if old == nil || old.Apply == nil {
		return nil, fmt.Errorf("%w: old component", ErrInvalidComponent)
	}
	if next == nil || next.Apply == nil {
		return nil, fmt.Errorf("%w: new component", ErrInvalidComponent)
	}
	source := r.runtimes[old]
	if source == nil {
		if alias, ok := r.aliases[old]; ok {
			source = r.runtimes[alias]
		}
	}
	if source == nil {
		return nil, nil
	}
	fibers := source.Fibers()
	if len(fibers) == 0 {
		return fibers, nil
	}

	target := r.runtimes[next]
	if target == nil {
		target = &Runtime{plugin: next}
		r.runtimes[next] = target
		r.order = append(r.order, target)
	}
	if old != next {
		delete(r.runtimes, old)
		r.aliases[old] = next
		for i, cur := range r.order {
			if cur == source {
				r.order = append(r.order[:i], r.order[i+1:]...)
				break
			}
		}
	}
	inject := make(map[string]any, len(next.Inject))
	meta := make(map[string]any, len(next.Inject))
	for k, v := range next.Inject {
		inject[k] = v
		if v != nil {
			meta[k] = v
		}
	}

	for _, f := range fibers {
		r.ctx.reflect.untrack(f)
		source.remove(f)
		f.runtime = target
		f.unregister = target.add(f)
		f.inject = make(map[string]any, len(inject))
		for k, v := range inject {
			f.inject[k] = v
		}
		f.meta = make(map[string]any, len(meta))
		for k, v := range meta {
			f.meta[k] = v
		}
		f.deps = make(map[string]*impl)
		r.ctx.reflect.track(f)
		for name := range f.inject {
			f.checkImpl(name)
		}
		f.ctx.Emit("internal/replace", f)
		f.revision++
		f.setEpoch(inactiveEpoch)
		f.refresh()
	}
	return fibers, nil
}

// InjectList 把服务名列表转换为必选依赖声明（对应官方 inject 的
// **数组形式** `inject: ['a', 'b']`）：值与官方一致，均为 nil，
// 即"必选依赖、无附加拦截配置"。
//
// 官方的 Inject.resolve 还会沿原型链合并类继承来的 inject 表；
// Go 没有原型链，多形态依赖用 map 直接表达即可（Plugin.Inject /
// EntryOptions.Inject 都是 map[string]any）。
func InjectList(names ...string) map[string]any {
	out := make(map[string]any, len(names))
	for _, name := range names {
		out[name] = nil
	}
	return out
}

// Inject 声明动态依赖：deps 满足时执行 apply 并追踪其全部效果，
// 任一依赖失满足时效果被逆序回收。等价于实例化一个匿名插件。
func (r *Registry) Inject(ctx *Context, deps map[string]any, apply func(ctx *Context) error) (*Fiber, error) {
	p := &Component{
		Name:   "inject",
		Inject: deps,
		Apply:  func(c *Context, _ any) error { return apply(c) },
	}
	return r.Use(ctx, p, nil)
}

// Delete 注销插件的全部实例。
func (r *Registry) Delete(p *Component) {
	rt := r.runtimes[p]
	if rt == nil {
		return
	}
	delete(r.runtimes, p)
	for i, cur := range r.order {
		if cur == rt {
			r.order = append(r.order[:i], r.order[i+1:]...)
			break
		}
	}
	for _, f := range append([]*Fiber(nil), rt.fibers...) {
		f.Dispose()
	}
}

func (r *Registry) deleteRuntime(p *Plugin) {
	delete(r.runtimes, p)
	for i, cur := range r.order {
		if cur != nil && cur.plugin == p {
			r.order = append(r.order[:i], r.order[i+1:]...)
			return
		}
	}
}
