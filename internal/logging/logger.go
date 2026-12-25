package logging

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Level 表示四级日志级别。
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// ParseLevel 将字符串转换为日志级别。
func ParseLevel(raw string) Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return LevelDebug
	case "warn", "warning":
		return LevelWarn
	case "error":
		return LevelError
	default:
		return LevelInfo
	}
}

// String 返回日志级别文本标识。
func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	default:
		return "INFO"
	}
}

// Entry 为单条结构化日志记录。
type Entry struct {
	Seq     uint64 `json:"seq"`
	Time    string `json:"time"`
	Level   string `json:"level"`
	Module  string `json:"module"`
	Message string `json:"message"`
}

// Stats 汇总运行期日志异常计数。
type Stats struct {
	Total      int    `json:"total"`
	WarnCount  int64  `json:"warn_count"`
	ErrorCount int64  `json:"error_count"`
	Level      string `json:"level"`
}

// Logger 提供线程安全的控制台输出与内存环形四级日志查询缓冲。
type Logger struct {
	mu         sync.RWMutex
	level      Level
	out        io.Writer
	entries    []Entry
	head       int
	count      int
	maxSize    int
	seq        uint64
	warnCount  int64
	errorCount int64
}

// New 创建日志器实例。
func New(level string, maxEntries int) *Logger {
	if maxEntries <= 0 {
		maxEntries = 600
	}
	return &Logger{
		level:   ParseLevel(level),
		out:     os.Stdout,
		entries: make([]Entry, maxEntries),
		maxSize: maxEntries,
	}
}

// SetOutput 允许测试或调用方重定向控制台输出流。
func (l *Logger) SetOutput(w io.Writer) {
	if w == nil {
		w = io.Discard
	}
	l.mu.Lock()
	l.out = w
	l.mu.Unlock()
}

// SetLevel 动态调整日志输出级别。
func (l *Logger) SetLevel(level string) {
	l.mu.Lock()
	l.level = ParseLevel(level)
	l.mu.Unlock()
}

// LevelString 返回当前生效的日志级别小写名称。
func (l *Logger) LevelString() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return strings.ToLower(l.level.String())
}

func (l *Logger) Debug(module, format string, args ...any) {
	l.log(LevelDebug, module, format, args...)
}
func (l *Logger) Info(module, format string, args ...any) { l.log(LevelInfo, module, format, args...) }
func (l *Logger) Warn(module, format string, args ...any) { l.log(LevelWarn, module, format, args...) }
func (l *Logger) Error(module, format string, args ...any) {
	l.log(LevelError, module, format, args...)
}

func (l *Logger) log(lv Level, module, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if lv == LevelWarn {
		l.warnCount++
	} else if lv == LevelError {
		l.errorCount++
	}
	if lv < l.level {
		return
	}
	l.seq++
	msg := fmt.Sprintf(format, args...)
	now := time.Now().Format("2006-01-02 15:04:05")
	if strings.TrimSpace(module) == "" {
		module = "System"
	}
	entry := Entry{
		Seq:     l.seq,
		Time:    now,
		Level:   lv.String(),
		Module:  module,
		Message: msg,
	}
	if l.count >= l.maxSize {
		l.entries[l.head] = entry
		l.head = (l.head + 1) % l.maxSize
	} else {
		idx := (l.head + l.count) % l.maxSize
		l.entries[idx] = entry
		l.count++
	}
	_, _ = fmt.Fprintf(l.out, "%s [%s] [%s] %s\n", now, lv.String(), module, msg)
}

// Query 返回最近 limit 条满足级别与关键词条件的日志（按时间升序）。
func (l *Logger) Query(limit int, levelFilter, keyword string) []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	filter := strings.ToUpper(strings.TrimSpace(levelFilter))
	kw := strings.ToLower(strings.TrimSpace(keyword))

	matched := make([]Entry, 0, l.count)
	for i := 0; i < l.count; i++ {
		e := l.entries[(l.head+i)%l.maxSize]
		if filter != "" && filter != "ALL" && !strings.EqualFold(e.Level, filter) {
			continue
		}
		if kw != "" {
			if !strings.Contains(strings.ToLower(e.Message), kw) &&
				!strings.Contains(strings.ToLower(e.Module), kw) &&
				!strings.Contains(strings.ToLower(e.Level), kw) {
				continue
			}
		}
		matched = append(matched, e)
	}
	if limit > 0 && len(matched) > limit {
		matched = matched[len(matched)-limit:]
	}
	return matched
}

// Stats 返回当前内存日志统计和异常计数。
func (l *Logger) Stats() Stats {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return Stats{
		Total:      l.count,
		WarnCount:  l.warnCount,
		ErrorCount: l.errorCount,
		Level:      strings.ToLower(l.level.String()),
	}
}

// Clear 清空内存环形日志缓冲。
func (l *Logger) Clear() {
	l.mu.Lock()
	clear(l.entries)
	l.head = 0
	l.count = 0
	l.mu.Unlock()
}
