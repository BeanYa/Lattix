package dispatch

import (
	"log"
	"runtime/debug"
)

// logRecoveredPanic 统一记录后台 goroutine/异步回调的 panic 与完整堆栈：
// 单个坏载荷/边界异常不得击穿整个面板进程。
func logRecoveredPanic(name string, recovered any) {
	log.Printf("dispatch: panic recovered in %s: %v\n%s", name, recovered, debug.Stack())
}

// runSafely 在当前 goroutine 内执行 fn 并 recover panic，返回是否发生 panic。
// 用于已被外部 goroutine 调度的异步入口（OnAgentConnect、HandleMessage、定时器
// 回调、outbox 单条消费等）。
func runSafely(name string, fn func()) (panicked bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panicked = true
			logRecoveredPanic(name, recovered)
		}
	}()
	fn()
	return false
}

// safeGo 启动一个带 panic recover 与堆栈日志的后台 goroutine。
// dispatch 包内所有后台循环/异步任务统一经此启动。
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				logRecoveredPanic(name, recovered)
			}
		}()
		fn()
	}()
}
