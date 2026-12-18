package zaplogmanager

import (
	"regexp"
	"sync"
	"time"
)

// 全局变量声明

var (
	// dateRegex 精确匹配带分隔符或纯数字的日期（包括但不限于：20231231、2023-12-31、2023_12_31）
	dateRegex       = regexp.MustCompile(`(?:^|[-_])(20\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12][0-9]|3[01]))(?:[-_.]|$)`)
	logExtRegex     = regexp.MustCompile(`\.log$`)
	gzExtRegex      = regexp.MustCompile(`\d{4}[-_]?(0[1-9]|1[0-2])[-_]?(0[1-9]|[12][0-9]|3[01]).*\.gz$`)
	fileLock        sync.Mutex
	currentLogRegex = regexp.MustCompile(`\.log$`) // 匹配当前正在写入的日志文件

	maxCurrentSize    = int64(1 << 30) // 1GB阈值
	sizeCheckInterval = time.Hour * 2  // 每两个小时检查一次
	dateFormat        = "20060102"     // 日期格式

	// processingTimeout 目录/文件处理任务的超时时间，超过则认为任务卡死并释放状态
	processingTimeout = time.Minute * 5

	// 任务最小执行间隔（防止多次调用时高频重复执行）
	taskLock    sync.Mutex
	lastRunTime time.Time
	minInterval = time.Second * 5
)
