package zaplogmanager

import (
	"sync"
	"time"

	"go.uber.org/zap"
)

// 定时任务调度模块

// compressionOnce 防止 StartLogCompression 被多次调用时启动多个并行调度器
//
// Bug 场景（修复前）：用户曾反馈"每天 01:00:00 在 1ms 内连续出现 3 条
// [开始处理目录...] DEBUG"，意味着有 3 个 scheduleDailyJob goroutine 并行运行。
//
// 可能的触发路径：
//  1. InitLogger 被多次触发（测试代码 / 热重载 / 程序残留）
//  2. 程序有多个实例在跑
//  3. 程序启动时刻恰好与调度时刻重合（waitDuration ≈ 0），timer 立即触发
//
// 加了 sync.Once 之后，无论 StartLogCompression 被调用多少次，
// 内部的首次压缩 + 每日调度 goroutine 只会启动一次。
var compressionOnce sync.Once

// StartLogCompression 启动日志压缩调度
// 参数说明：hour(小时) minute(分钟) second(秒) - 每天运行时间
// compressMaxSave: 压缩文件保留时间 logDirs: 需要监控的日志目录
//
// 线程安全：无论被调用多少次（包括并发调用），实际启动的 scheduler goroutine
// 永远只有一个。重复调用会被静默忽略，不打日志（避免日志循环）。
func StartLogCompression(hour, minute, second int, compressMaxSave time.Duration, logDirs ...string) {
	compressionOnce.Do(func() {
		zap.S().Debugf("开始启动首次日志压缩和清理...")
		safeRunCompressionJob(logDirs, compressMaxSave)

		// 启动定时任务
		go scheduleDailyJob(hour, minute, second, compressMaxSave, logDirs...)
	})
}

// scheduleDailyJob 核心调度逻辑
func scheduleDailyJob(hour, minute, second int, compressMaxSave time.Duration, logDirs ...string) {
	// 保证只在一个循环中触发
	for {
		// 计算到下次执行时间的延迟
		next := nextRunTime(hour, minute, second)
		waitDuration := time.Until(next)

		// 创建精准定时器
		timer := time.NewTimer(waitDuration)
		<-timer.C // 等待到目标时间

		// 执行压缩任务
		safeRunCompressionJob(logDirs, compressMaxSave)

		// 重置定时器为24小时循环
		timer.Stop() // 清除已到期定时器
	}
}

// 计算下一个执行时刻（精确到秒）
func nextRunTime(targetHour, targetMin, targetSec int) time.Time {
	now := time.Now().Truncate(time.Second) // 去掉纳秒级时间

	// 构造目标时间
	next := time.Date(
		now.Year(), now.Month(), now.Day(),
		targetHour, targetMin, targetSec, 0,
		now.Location(),
	)

	// 如果今天的时间已过，则设置为明天
	if next.Before(now) {
		next = next.AddDate(0, 0, 1)
	}

	return next
}
