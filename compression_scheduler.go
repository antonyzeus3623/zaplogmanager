package zaplogmanager

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
// 内部的首次压缩 + 每日调度 goroutine + 大小监控 goroutine 只会启动一次。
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

		// 启动每日定时任务
		go scheduleDailyJob(hour, minute, second, compressMaxSave, logDirs...)

		// 启动一个独立 goroutine 来执行定时大小监控任务
		go func() {
			ticker := time.NewTicker(sizeCheckInterval)
			defer ticker.Stop()

			for range ticker.C {
				zap.S().Debugf("启动小时级日志大小监控...")
				safeRunCompressionJob(logDirs, compressMaxSave)
			}
		}()
	})
}

// scheduleDailyJob 核心调度逻辑
func scheduleDailyJob(hour, minute, second int, compressMaxSave time.Duration, logDirs ...string) {
	for {
		next := nextRunTime(hour, minute, second)
		timer := time.NewTimer(time.Until(next))
		<-timer.C

		if isTargetHour(next, hour) {
			// 执行压缩任务
			safeRunCompressionJob(logDirs, compressMaxSave)

			// 执行跨天压缩
			fileLock.Lock()
			processOvernightLogs(logDirs, compressMaxSave)
			fileLock.Unlock()
		}

		timer.Stop()
	}
}

func processOvernightLogs(logDirs []string, compressMaxSave time.Duration) {
	yesterday := time.Now().AddDate(0, 0, -1).Format(dateFormat)

	for _, dir := range logDirs {
		// 处理跨天日志
		err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if currentLogRegex.MatchString(path) && isYesterdayLog(path, yesterday) {
				zap.S().Infof("检测到跨天日志：%s", path)
				if err := forceCompressOvernightLog(path); err != nil {
					zap.S().Errorf("跨天压缩失败：%v", err)
				}
			}
			return nil
		})
		if err != nil {
			zap.S().Error(err)
			return
		}

		// 清理过期压缩日志
		if err := cleanExpiredGzLogs(dir, compressMaxSave); err != nil {
			zap.S().Errorf("清理过期日志失败：%v", err)
		}
	}
}

// isTargetHour 判断是否是目标小时
func isTargetHour(t time.Time, targetHour int) bool {
	return t.Hour() == targetHour
}

// forceCompressOvernightLog 跨天压缩
func forceCompressOvernightLog(src string) error {
	// 保持原始文件名格式，只添加序号和.gz后缀
	baseName := src
	compressedName := fmt.Sprintf("%s.1.gz", baseName)

	// 检查是否已存在压缩文件
	if _, err := os.Stat(compressedName); err == nil {
		return compressCurrentLogWithIndex(src)
	}

	// 执行压缩
	if err := gzipLogFileWithIndex(src, compressedName); err != nil {
		return fmt.Errorf("跨天压缩失败: %w", err)
	}

	// 压缩成功后删除原文件
	return os.Remove(src)
}

func isYesterdayLog(path string, yesterday string) bool {
	baseName := filepath.Base(path)
	return strings.Contains(baseName, yesterday) && !gzExtRegex.MatchString(baseName)
}

// 计算下一个执行时刻（精确到秒）
func nextRunTime(targetHour, targetMin, targetSec int) time.Time {
	return nextRunTimeFrom(time.Now(), targetHour, targetMin, targetSec)
}

// nextRunTimeFrom 基于给定时间计算下一个执行时刻，便于单元测试
func nextRunTimeFrom(now time.Time, targetHour, targetMin, targetSec int) time.Time {
	now = now.Truncate(time.Second) // 去掉纳秒级时间

	// 构造目标时间
	next := time.Date(
		now.Year(), now.Month(), now.Day(),
		targetHour, targetMin, targetSec, 0,
		now.Location(),
	)

	// 目标时间不晚于当前时间时（含"相等"），顺延到下一天。
	//
	// 历史 Bug：这里原来用的是 next.Before(now)，严格小于。
	// 定时器在 01:00:00 触发后，now 截断到整秒后恰好等于 next，
	// Before 返回 false，next 没有顺延到明天，time.Until(next) 为负数，
	// 定时器立即再次触发 —— 于是从 01:00:00.000 到 01:00:00.999
	// 形成自旋，每秒空转上千轮，日志里刷出数千行 DEBUG。
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}

	return next
}
