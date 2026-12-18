package zaplogmanager

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestNextRunTimeNoSpin 回归测试：定时器不能在目标时刻自旋。
//
// 历史 Bug：nextRunTime 用 time.Now().Truncate(time.Second) 取当前时间，
// 并用 next.Before(now) 判断是否顺延。定时器在 01:00:00 触发后，
// 截断后的 now 恰好等于 next，Before 返回 false，next 没有顺延，
// time.Until(next) 为负数 -> 定时器立即再次触发 -> 01:00:00 这一秒内自旋上千轮。
func TestNextRunTimeNoSpin(t *testing.T) {
	// 场景1：恰好在目标时刻（带毫秒余量）被触发
	now := time.Date(2026, 12, 18, 1, 0, 0, int(21*time.Millisecond), time.Local)
	next := nextRunTimeFrom(now, 1, 0, 0)

	if !next.After(now) {
		t.Fatalf("定时器会立即再次触发，形成自旋：now=%v next=%v", now, next)
	}
	if delay := next.Sub(now); delay < 23*time.Hour || delay > 25*time.Hour {
		t.Fatalf("顺延间隔异常，期望约 24h，实际 %v", delay)
	}
	if next.Hour() != 1 || next.Minute() != 0 || next.Second() != 0 {
		t.Fatalf("顺延后应保持 01:00:00，实际 %v", next)
	}

	// 场景2：目标时刻之前触发，应当安排在当天
	now = time.Date(2026, 12, 18, 0, 30, 0, 0, time.Local)
	next = nextRunTimeFrom(now, 1, 0, 0)
	if !next.After(now) {
		t.Fatalf("next 必须晚于 now：now=%v next=%v", now, next)
	}
	if next.Day() != 18 || next.Hour() != 1 {
		t.Fatalf("应安排在当天 01:00，实际 %v", next)
	}

	// 场景3：目标时刻恰好整秒相等，也必须顺延（这是自旋的触发条件）
	now = time.Date(2026, 12, 18, 1, 0, 0, 0, time.Local)
	next = nextRunTimeFrom(now, 1, 0, 0)
	if !next.After(now) {
		t.Fatalf("整秒相等时必须顺延，否则定时器立即触发形成自旋：now=%v next=%v", now, next)
	}
}

// TestRunCompressionJobWithRelativePath 回归测试：相对路径目录下，
// 压缩任务不能因为"处理中"状态无法释放而永久失效。
//
// 历史 Bug：processingDirs 用相对路径标记（如 "logs/warn"），
// 却在 goroutine 结束时用绝对路径删除（如 "/opt/app/logs/warn"），
// 导致状态永远残留，后续每次调度都直接跳过，日志压缩永久失效。
func TestRunCompressionJobWithRelativePath(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	// 模拟生产环境：每次成功执行压缩任务都会更新 lastRunTime，
	// 因此旧代码里"用全局 lastRunTime 判断状态是否过期"的清理逻辑永远不会触发，
	// processingDirs 里的残留无法被自动清理（这正是生产上压缩任务失效的原因）。
	markTaskRan := func() {
		taskLock.Lock()
		lastRunTime = time.Now()
		taskLock.Unlock()
	}

	// 第一次运行：造一个"昨天"的日志文件，期望被压缩成 .gz
	writeOldLog(t, "logs", "app-1")
	markTaskRan()
	runCompressionJob([]string{"logs"}, 720*time.Hour)
	assertCompressed(t, "logs", "app-1")

	// 第二次运行：再放一个昨天的日志文件。
	// 若"处理中"状态无法释放，这一轮会被直接跳过，文件不会被压缩。
	writeOldLog(t, "logs", "app-2")
	markTaskRan()
	runCompressionJob([]string{"logs"}, 720*time.Hour)
	assertCompressed(t, "logs", "app-2")

	// 状态必须已释放
	processingMu.Lock()
	remain := len(processingDirs)
	processingMu.Unlock()
	if remain != 0 {
		t.Fatalf("processingDirs 未释放，残留 %d 个目录（压缩任务将永久失效）", remain)
	}
}

// TestCollectLogDirs 回归测试：未配置的日志文件不能把当前工作目录纳入监控
func TestCollectLogDirs(t *testing.T) {
	dirs := collectLogDirs("logs/warn/warn.log", "logs/info/info.log", "logs/info/info.log", "")
	if len(dirs) != 2 {
		t.Fatalf("期望 2 个去重后的目录，实际 %d 个：%v", len(dirs), dirs)
	}
	for _, d := range dirs {
		if d == "." {
			t.Fatalf("空日志路径导致当前工作目录被纳入监控：%v", dirs)
		}
	}

	if got := collectLogDirs(""); len(got) != 0 {
		t.Fatalf("全部为空时不应产生目录，实际 %v", got)
	}
}

// writeOldLog 在 dir 下生成一个"昨天"的 .log 文件
func writeOldLog(t *testing.T, dir, name string) {
	t.Helper()
	day := time.Now().AddDate(0, 0, -1).Format("20060102")
	path := filepath.Join(dir, name+"-"+day+".log")
	if err := os.WriteFile(path, []byte("log content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// assertCompressed 断言对应日志已经被压缩成 .gz
func assertCompressed(t *testing.T, dir, name string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, name+"-*.log.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		t.Fatalf("%s 未被压缩，压缩任务已失效", name)
	}
}
