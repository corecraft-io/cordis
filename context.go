package cordis

import "fmt"

// Context 是统一上下文（论文 §3.3 的 unified context）：
// 既承载效果追踪（通过 fiber），也承载协效应解析（通过 isolate/intercept 链）。
//
// Context 是不可变链式结构：Extend 派生子层，查找沿父链向上。
// 同名服务在不同 isolate 域中互不可见；intercept 沿链合并，
// 子层配置覆盖父层。
type Context struct {
	app        *App
	parent     *Context
	fiber      *Fiber
	entry      *Entry            // 声明式配置层：本链所属的入口（沿链继承）
	isolates   map[string]string // name → realm 标签（"" 为默认域）
	intercepts map[string]any    // name → 拦截配置

	// 以下三个核心服务仅挂载于根上下文。
	registry *Registry
	events   *Events
	reflect  *Reflect

	// eventFilter 由分发方在 Emit 时注入（对应官方实现的
	// symbols.filter），用于 isolate 域感知的事件路由。
	eventFilter func(hookCtx *Context) bool
}

func newRootContext(app *App) *Context {
	root := &Context{app: app}
	root.fiber = newRootFiber(root)
	root.registry = newRegistry(root)
	root.events = newEvents(root)
	root.reflect = newReflect(root)
	return root
}

// Is 判断 value 是否为本运行时的上下文（对应官方的 Context.is()）。
// 官方实现靠 symbol 标记判断（能识别派生副本与 Proxy），Go 的类型系统
// 下只需一次类型断言即可达到同等效果。
func Is(value any) bool {
	c, ok := value.(*Context)
	return ok && c != nil
}

// App 返回所属应用。
func (c *Context) App() *App { return c.app }

// Fiber 返回当前上下文所属的 Fiber。
func (c *Context) Fiber() *Fiber { return c.fiber }

// Root 返回根上下文。
func (c *Context) Root() *Context { return c.app.root }

// Registry / Events / Reflect 返回核心服务（挂载于根上下文）。
func (c *Context) Registry() *Registry { return c.app.root.registry }
func (c *Context) Events() *Events     { return c.app.root.events }
func (c *Context) Reflect() *Reflect   { return c.app.root.reflect }

// Std 返回官方 ctx.std 命名空间的 Go 对应（上游 #383）。
// Go 没有 Proxy，不能写成 ctx.std.fs；标准服务以显式的
// "std:<name>" 服务名解析，见 Std.Get。
func (c *Context) Std() StdNamespace { return StdNamespace{ctx: c} }

// StdNamespace 是 std 标准服务命名空间。
type StdNamespace struct {
	ctx *Context
}

// Get 解析 std 命名空间下的服务。
func (s StdNamespace) Get(name string) (any, bool) { return s.ctx.Get("std:" + name) }

// Has 判断 std 命名空间下是否存在该服务。
func (s StdNamespace) Has(name string) bool { _, ok := s.Get(name); return ok }

// Logger 返回与本上下文绑定的日志器（内置标准服务）。
func (s StdNamespace) Logger() *Logger { return s.ctx.app.logger.forContext(s.ctx, "") }

// ProvideStd 在 std 命名空间注册一个服务。
func (c *Context) ProvideStd(name string, value any, check func() bool) (Dispose, error) {
	return c.Provide("std:"+name, value, check)
}

// Entry 返回本链所属的声明式入口（无 loader 层时为 nil）。
func (c *Context) Entry() *Entry { return c.entry }

// Spec 返回离本上下文最近的声明式入口，对应官方 ctx.spec 属性。
// Go 侧无 Proxy，统一用显式方法；它与 Entry() 是同一个对象。
func (c *Context) Spec() *Entry { return c.entry }

// Logger 返回绑定本上下文的日志器：名字取显式参数 > 拦截配置
// （`ctx.Intercept("logger", …)`）> 所属插件名，级别阈值同样可由拦截
// 配置覆盖（缺省 LevelInfo）。输出的消息带上发起实例的名字与实例号，
// 便于在同一个进程里区分同插件的多个实例。
func (c *Context) Logger(name ...string) *Logger {
	explicit := ""
	if len(name) > 0 {
		explicit = name[0]
	}
	return c.app.logger.forContext(c, explicit)
}

// extend 派生子上下文。fiber 非 nil 时子上下文挂载该 fiber
// （每个 fiber 的 ctx 都是其父 ctx 的扩展层）；isolates/intercepts
// 为该层的覆盖项，查找沿父链向上；entry 沿链继承。
func (c *Context) extend(fiber *Fiber, isolates map[string]string, intercepts map[string]any) *Context {
	if fiber == nil {
		fiber = c.fiber
	}
	return &Context{
		app:        c.app,
		parent:     c,
		fiber:      fiber,
		entry:      c.entry,
		isolates:   isolates,
		intercepts: intercepts,
	}
}

// extendWithEntry 派生携带入口引用的子上下文（loader 层专用）：
// 在该链上实例化的全部 fiber 都能通过 Context.Entry() 找到入口。
func (c *Context) extendWithEntry(e *Entry, isolates map[string]string, intercepts map[string]any) *Context {
	child := c.extend(nil, isolates, intercepts)
	child.entry = e
	return child
}

// Isolate 派生一个对 name 服务启用新隔离域的上下文。
// 同域（相同 realm 标签）的上下文共享服务实例，不同域互不可见。
func (c *Context) Isolate(name, realm string) *Context {
	return c.extend(nil, map[string]string{name: realm}, nil)
}

// Intercept 派生一个对 name 服务携带拦截配置的上下文，
// 供该服务的提供者在构造实例时读取。
func (c *Context) Intercept(name string, config any) *Context {
	return c.extend(nil, nil, map[string]any{name: config})
}

// isolateKey 解析 name 在当前链上的隔离域键。
// 沿父链向上取最近定义；均未定义时落入默认域。
func (c *Context) isolateKey(name string) isolateKey {
	for ctx := c; ctx != nil; ctx = ctx.parent {
		if realm, ok := ctx.isolates[name]; ok {
			return isolateKey{name: name, realm: realm}
		}
	}
	return isolateKey{name: name}
}

// InterceptOf 返回 name 的拦截配置：沿链**自远及近逐层合并**
// （对应官方实现的 Service[resolveConfig]：逐层 Object.assign）。
//
// fiber 的 inject 元数据作为最远的一层参与合并，显式 Intercept 覆盖它。
//
// 合并规则：相邻两层同为 map[string]any 时按键浅合并（近层覆盖同名键），
// 其余情况近层整体替换——非 map 的配置没有"键"可谈，按整体替换是
// 唯一可定义的语义。合并结果总是新建的 map，调用方拿到的配置
// 与任何一层的原值都不共享（改它不会污染上层声明）。
func (c *Context) InterceptOf(name string) (any, bool) {
	// 先按近→远收集上下文链上的层；inject 元数据追加到末尾，
	// 作为最远的一层（最低优先级），显式 Intercept 压在它上面。
	// 对应上游 #206 的 resolveConfig 顺序。
	layers := make([]any, 0, 3)
	for ctx := c; ctx != nil; ctx = ctx.parent {
		if cfg, ok := ctx.intercepts[name]; ok {
			layers = append(layers, cfg)
		}
	}
	if c.fiber != nil && c.fiber.meta != nil {
		if cfg, ok := c.fiber.meta[name]; ok {
			layers = append(layers, cfg)
		}
	}
	if len(layers) == 0 {
		return nil, false
	}
	merged := copyIntercept(layers[len(layers)-1]) // 最远的一层
	for i := len(layers) - 2; i >= 0; i-- {
		merged = mergeIntercept(merged, layers[i])
	}
	return merged, true
}

// copyIntercept 复制一层配置，使合并结果的任何一层都不与声明共享。
func copyIntercept(cfg any) any {
	m, ok := cfg.(map[string]any)
	if !ok {
		return cfg
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// mergeIntercept 把近层 near 合并到远层 far 之上。
func mergeIntercept(far, near any) any {
	farMap, ok := far.(map[string]any)
	if !ok {
		return near
	}
	nearMap, ok := near.(map[string]any)
	if !ok {
		return near
	}
	out := make(map[string]any, len(farMap)+len(nearMap))
	for k, v := range farMap {
		out[k] = v
	}
	for k, v := range nearMap {
		out[k] = v
	}
	return out
}

// Get 解析服务 name。
//
// 分发 internal/get 洋葱链（仅在有人监听时）：监听器可直接给出值，
// 或调用 next 拿到链尾的解析结果（ServiceLookup）。链尾即下面的
// lookup——沿 Fiber 父链向上查找最近的可访问实现。
func (c *Context) Get(name string) (any, bool) {
	e := c.app.root.events
	if len(e.hooks["internal/get"]) == 0 {
		return c.lookup(name)
	}
	result := c.Waterfall("internal/get", func() any {
		v, ok := c.lookup(name)
		return ServiceLookup{Value: v, OK: ok}
	}, name)
	switch got := result.(type) {
	case ServiceLookup:
		return got.Value, got.OK
	case nil:
		return nil, false
	default:
		// 监听器直接给出了值：视为命中。
		return got, true
	}
}

// ServiceLookup 是 internal/get 链尾的解析结果。
type ServiceLookup struct {
	Value any
	OK    bool
}

// lookup 解析服务 name：从当前 Fiber 沿父链向上查找最近的可访问实现。
// 域校验：仅接受注册域键与调用方一致的服务实现；跨越 fiber 边界
// 时还要求父上下文的域键不变——同名服务在不同域中互不可见。
//
// 状态校验：命中**他人**（祖先 fiber 或依赖快照中的提供者）持有的
// 实现时，要求提供者仍处于 ACTIVE——服务撤销分两阶段（先摘除全局
// 可见性、待依赖者下线后再清理提供者自身的服务表），若不做此校验，
// 撤销窗口内的旁观 fiber 会读到已被摘除的实现。命中自身提供的服务
// 则放行（提供者自身的 LIFO 撤销仍需访问自己的服务）。
//
// "spec" 是 loader 层的虚拟服务（对应官方 ctx.spec）：由上下文链携带，
// 不经 Reflect 注册，因此没有注册/卸载的时序窗口。显式 Provided 的同名
// 服务优先；这里只在沿链找不到实现时回退到最近的入口。
//
// 找不到时返回 (nil, false)，不区分「未注册」与「注册者未激活」——
// 两者对依赖者而言都意味着依赖未满足。
func (c *Context) lookup(name string) (any, bool) {
	key := c.isolateKey(name)
	f := c.fiber
	for {
		if f.store != nil {
			if impl, ok := f.store[name]; ok {
				if impl.key == key && (impl.fiber == c.fiber || impl.fiber.state == StateActive) {
					return impl.value, true
				}
				// 同名服务注册在其他域，或提供者正在卸载：
				// 本域视作不存在，继续沿链查找。
			}
		}
		if name == "spec" && c.entry != nil {
			return c.entry, true
		}
		if _, injected := f.inject[name]; injected {
			return nil, false
		}
		if f.runtime == nil {
			return nil, false
		}
		if f.parent.isolateKey(name) != key {
			return nil, false
		}
		f = f.parent.fiber
	}
}

// GetMust 同 Get，但失败时 panic（适用于已知服务存在的场景）。
func (c *Context) GetMust(name string) any {
	v, ok := c.Get(name)
	if !ok {
		panic(ErrServiceNotFound)
	}
	return v
}

// Effect 在当前 Fiber 上创建效果（见 Fiber.Effect）。
func (c *Context) Effect(label string, execute func() (Dispose, error)) (Dispose, error) {
	return c.fiber.Effect(label, execute)
}

// EffectIter 在当前 Fiber 上创建增量效果（见 Fiber.EffectIter）。
func (c *Context) EffectIter(label string, iter func(yield func(Dispose))) Dispose {
	return c.fiber.EffectIter(label, iter)
}

// On 注册事件监听器，随当前 Fiber 卸载自动回收（见 Events.On）。
// opts 可指定 Prepend（插入注册序头部）与 Global（绕过 isolate 域过滤）。
func (c *Context) On(name string, listener Listener, opts ...ListenOptions) (Dispose, error) {
	return c.app.root.events.On(c, name, listener, opts...)
}

// Once 注册一次性监听器（见 Events.Once）。
func (c *Context) Once(name string, listener Listener, opts ...ListenOptions) (Dispose, error) {
	return c.app.root.events.Once(c, name, listener, opts...)
}

// Emit 同步分发事件。
func (c *Context) Emit(name string, args ...any) {
	c.app.root.events.Emit(c, name, args...)
}

// EmitErr 分发事件并返回监听器 panic 的聚合错误（见 Events.EmitErr）。
func (c *Context) EmitErr(name string, args ...any) error {
	return c.app.root.events.EmitErr(c, name, args...)
}

// Serial 串行分发；首个非 nil 的返回值终止分发（见 Events.Serial）。
func (c *Context) Serial(name string, args ...any) any {
	return c.app.root.events.Serial(c, name, args...)
}

// Bail 同 Serial，但同步抛出 panic（见 Events.Bail）。
func (c *Context) Bail(name string, args ...any) any {
	return c.app.root.events.Bail(c, name, args...)
}

// Parallel 分发并聚合全部错误（见 Events.Parallel）。
func (c *Context) Parallel(name string, args ...any) error {
	return c.app.root.events.Parallel(c, name, args...)
}

// Waterfall 洋葱式分发事件（见 Events.Waterfall）：terminal 是链尾
// 的默认行为，监听器不调用 next 即终止分发。
func (c *Context) Waterfall(name string, terminal func() any, args ...any) any {
	return c.app.root.events.Waterfall(c, name, terminal, args...)
}

// Use 在当前上下文实例化组件（对应官方 ctx.use()）。
func (c *Context) Use(comp *Component, config any) (*Fiber, error) {
	return c.app.root.registry.Use(c, comp, config)
}

// UseInject 同 Use，但以 inject 覆盖组件声明的依赖表。
func (c *Context) UseInject(comp *Component, config any, inject map[string]any) (*Fiber, error) {
	return c.app.root.registry.UseInject(c, comp, config, inject)
}

// Plugin 是 Use 的旧名。
// Deprecated: use Use.
func (c *Context) Plugin(p *Plugin, config any) (*Fiber, error) {
	return c.Use(p, config)
}

// Inject 声明动态依赖：deps 满足时执行 apply，任一失满足时
// 撤销 apply 创建的全部效果。等价于注册一个匿名插件。
func (c *Context) Inject(deps map[string]any, apply func(ctx *Context) error) (*Fiber, error) {
	return c.app.root.registry.Inject(c, deps, apply)
}

// Provide 注册服务（见 Reflect.Provide）。返回的 Dispose 与
// 当前 Fiber 生命周期绑定：Fiber 卸载或手动调用时撤销注册。
func (c *Context) Provide(name string, value any, check func() bool) (Dispose, error) {
	return c.app.root.reflect.Provide(c, name, value, check)
}

// Set 更新当前 Fiber 注册的服务值。
//
// 分发 internal/set 洋葱链（仅在有人监听时）：监听器返回 bool 表示
// 这次写入是否成立（false → 返回 ErrServiceNotSet），调用 next 则交给
// 链尾的 Reflect.Set。
func (c *Context) Set(name string, value any) error {
	e := c.app.root.events
	if len(e.hooks["internal/set"]) == 0 {
		return c.app.root.reflect.Set(c, name, value)
	}
	result := c.Waterfall("internal/set", func() any {
		return c.app.root.reflect.Set(c, name, value) == nil
	}, name, value)
	if ok, isBool := result.(bool); !isBool || !ok {
		return fmt.Errorf("%w: %q", ErrServiceNotSet, name)
	}
	return nil
}
