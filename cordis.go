// Package cordis 是论文《Spatiotemporal Composability》所提出的
// 时空可组合组件模型的 Go 实现。
//
// 论文的核心主张是：组件系统应同时具备两个维度的可组合性——
//
//   - 时间维（temporal）：每个副作用都携带显式的逆操作，由运行时追踪，
//     组件卸载时环境能被完全还原（revertible effects）；
//   - 空间维（spatial）：组件以协效应（coeffect）形式声明对服务的依赖，
//     依赖的满足状态变化时，运行时自动驱动组件的加载与卸载
//     （reactive coeffects）。
//
// 本实现与官方 TypeScript 实现的概念映射：
//
//	Fiber        组件的运行时实例，持有效果追踪表与生命周期状态机
//	epoch        目标视图标识：由当前依赖集合推导，驱动 reload/unload 惯性链
//	Reflect      协效应存储：isolate 域键 → 服务实现
//	Registry     插件注册表：相同 Plugin 的多次实例化共享 Runtime
//	Events       事件总线，监听器随注册它的 Fiber 生命周期自动回收
//	Loader       声明式配置层：Entry/EntryGroup/EntryTree 及协调（reconciliation）
//
// 并发模型：与 JavaScript 单线程事件循环对齐，App 内置一个调度器
// goroutine。所有状态转换任务在其中串行执行；用户回调（Apply、Dispose、
// 事件监听器）天然运行于调度器内，可直接调用 Context 上的任何 API 而
// 无需加锁。外部 goroutine 通过 App.Do 进入。
package cordis

import "errors"

// Dispose 撤销一个副作用。实现必须在语义上完全逆转其创建的操作。
// Dispose 必须幂等：重复调用不产生额外效果。
type Dispose func()

// FiberState 组件生命周期状态，与论文 §4 的生命周期规则对应。
type FiberState int

const (
	// StatePending 已注册但依赖未满足，等待激活。
	StatePending FiberState = iota
	// StateLoading 依赖已满足，正在执行组件逻辑。
	StateLoading
	// StateActive 组件逻辑执行成功且全部依赖仍然满足。
	StateActive
	// StateFailed 组件执行失败——首次加载、重载或 Update 中出错，
	// 或配置未通过 Validate；产生的效果已被回收，等待下次
	// Update 清除错误后重新启动。
	StateFailed
	// StateDisposed 已从父上下文注销，生命周期终结。
	StateDisposed
	// StateUnloading 正在按 LIFO 逆序回收效果。
	StateUnloading
	// StateUpdating 正在处理一次配置更新（Fiber 仍在提供服务）。
	// 对应官方 FiberState.UPDATING；由 State() 计算返回，不参与状态机推导。
	StateUpdating
)

func (s FiberState) String() string {
	switch s {
	case StatePending:
		return "pending"
	case StateLoading:
		return "loading"
	case StateActive:
		return "active"
	case StateFailed:
		return "failed"
	case StateDisposed:
		return "disposed"
	case StateUnloading:
		return "unloading"
	case StateUpdating:
		return "updating"
	}
	return "unknown"
}

var (
	// ErrInactiveEffect 在已失活的上下文上创建效果时返回，
	// 对应官方实现的 CordisError('INACTIVE_EFFECT')。
	ErrInactiveEffect = errors.New("cordis: cannot create effect on inactive context")
	// ErrServiceDuplicate 同一隔离域内重复注册同名服务。
	ErrServiceDuplicate = errors.New("cordis: duplicate service registration")
	// ErrServiceNotFound 请求的服务在当前隔离域中不可见。
	// ErrServiceNotSet 写入服务未成立（当前 Fiber 未注册该服务，
	// 或 internal/set 链上的监听器否决了本次写入）。
	ErrServiceNotSet   = errors.New("cordis: service not set")
	ErrServiceNotFound = errors.New("cordis: service not found")
	// ErrInvalidComponent Component.Apply 为 nil。
	ErrInvalidComponent = errors.New("cordis: invalid component, apply must not be nil")
	// ErrInvalidPlugin 是旧名，保留兼容；请用 ErrInvalidComponent。
	// Deprecated: use ErrInvalidComponent.
	ErrInvalidPlugin = ErrInvalidComponent
	// ErrDuplicateNext waterfall 链上的 next 在同一次调用帧内被使用了
	// 两次（含把 next 保存到外层帧后再调用）。这是监听器的编程错误，
	// 对应官方实现的 "next() called multiple times"。
	ErrDuplicateNext = errors.New("cordis: next() called multiple times")
)

// Component 描述一个可组合组件（论文中的 component definition）。
// 对齐上游 #307 的 Component 命名；实例化入口是 Context.Use /
// Registry.Use（官方 use()）。
//
// Inject 声明协效应：键为服务名，值为传给该服务提供者的拦截配置
// （nil 表示必选依赖、无附加配置）。声明后本组件的激活与否交由
// 运行时根据依赖满足状态自动驱动。
type Component struct {
	Name   string
	Inject map[string]any
	// Validate 校验（并可规范化）配置，返回交给组件的配置。
	Validate func(config any) (any, error)
	// Simplify 把运行期配置还原为**可持久化**的形态。loader 回写入口
	// 配置时先过它（对应官方 Config.simplify）：例如把已展开的结构体
	// 折叠回原始字段，避免持久化出不认识的中间形态。
	Simplify func(config any) any
	// Config 在每次加载/重载时于实例上下文中求值配置，执行于 Validate
	// 之前。对应官方 use() 的 config(config, resolve) 选项：可在此展开
	// 表达式、读取已解析的依赖或 spec 服务。返回 error 时本次加载失败，
	// 错误经 Fiber.Err() 暴露。
	Config func(ctx *Context, config any) (any, error)
	Apply  func(ctx *Context, config any) error
}

// Plugin 是 Component 的旧名。
// Deprecated: use Component.
type Plugin = Component

// Settled 是实例处于稳定态时的一次性快照（对应官方 fiber.settled）。
// Go 的 Component.Apply 不返回实例对象，因此 Value 取已解析的配置；
// 其余字段与上游一一对应。
type Settled struct {
	State   FiberState
	Value   any
	Err     error
	Missing []string
}
