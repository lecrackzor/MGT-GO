package utils

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Logger provides file and console logging with per-run rotation
type Logger struct {
	mu         sync.Mutex
	logFile    *os.File
	logDir     string
	logPath    string // Full path to current log file
	consoleLog *log.Logger
	fileLog    *log.Logger
}

var globalLogger *Logger
var globalLoggerOnce sync.Once

// consoleLogger is the last-resort logger used when the log directory cannot
// be created or opened. Without it, a failed InitLogger leaves a nil global
// logger whose first Printf panics; scheduled runs can hit this when their
// working directory is not writable.
func consoleLogger() *Logger {
	return &Logger{consoleLog: log.New(os.Stderr, "", log.LstdFlags)}
}

// InitLogger initializes the global logger
func InitLogger(logDir string) error {
	var err error
	globalLoggerOnce.Do(func() {
		globalLogger, err = NewLogger(logDir)
		if err != nil {
			globalLogger = consoleLogger()
		}
	})
	if globalLogger == nil {
		globalLogger = consoleLogger()
	}
	return err
}

// InitConsoleLogger installs a console-only logger when file logging is
// disabled by settings, so the first Logf does not lazily create ./logs.
func InitConsoleLogger() {
	globalLoggerOnce.Do(func() {
		globalLogger = consoleLogger()
	})
	if globalLogger == nil {
		globalLogger = consoleLogger()
	}
}

// GetLogger returns the global logger instance
func GetLogger() *Logger {
	if globalLogger == nil {
		// Initialize with default directory if not already initialized
		globalLoggerOnce.Do(func() {
			globalLogger, _ = NewLogger("./logs")
			if globalLogger == nil {
				globalLogger = consoleLogger()
			}
		})
		if globalLogger == nil {
			globalLogger = consoleLogger()
		}
	}
	return globalLogger
}

// NewLogger creates a new logger instance with per-run log file
func NewLogger(logDir string) (*Logger, error) {
	// Refuse a symlinked logs directory; MkdirAll would follow it elsewhere.
	if info, err := os.Lstat(logDir); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return nil, fmt.Errorf("log directory %s is not a real directory", logDir)
	}
	// Create logs directory if it doesn't exist
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create log directory: %w", err)
	}
	// Re-check after creation: a swap between the Lstat above and MkdirAll (or
	// right after it) must not leave us writing into a symlinked directory.
	if info, err := os.Lstat(logDir); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("log directory %s is not a real directory", logDir)
	}

	logger := &Logger{
		logDir: logDir,
	}

	// Create log file with timestamp (per-run)
	// Format: YYYY-MM-DD_HH-MM-SS.log
	now := time.Now()
	logFileName := fmt.Sprintf("%s.log", now.Format("2006-01-02_15-04-05"))
	logPath := filepath.Join(logDir, logFileName)
	// Open with O_NOFOLLOW (Unix) and verify the descriptor is regular, closing
	// the symlink swap window at a predictable log name.
	file, err := openLogFileNoFollow(logPath, true)
	if err != nil {
		return nil, fmt.Errorf("failed to open log file: %w", err)
	}

	logger.logFile = file
	logger.logPath = logPath

	// The process has no console window. Keep every line in the log file.
	logger.fileLog = log.New(file, "", log.LstdFlags)
	logger.consoleLog = log.New(io.Discard, "", log.LstdFlags)
	log.SetOutput(logger)
	log.SetFlags(log.LstdFlags)

	return logger, nil
}

// Write implements io.Writer so the standard logger lands in the same file.
func (l *Logger) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logFile == nil {
		return len(p), nil
	}
	return l.logFile.Write(p)
}

// Tail returns the current log path and its trailing bytes.
func (l *Logger) Tail(maxBytes int) (string, string) {
	if l == nil {
		return "", ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logFile == nil {
		return l.logPath, ""
	}
	info, err := l.logFile.Stat()
	if err != nil || info.Size() == 0 {
		return l.logPath, ""
	}
	size := info.Size()
	start := int64(0)
	if maxBytes > 0 && size > int64(maxBytes) {
		start = size - int64(maxBytes)
	}
	buf := make([]byte, size-start)
	n, err := l.logFile.ReadAt(buf, start)
	if n == 0 && err != nil {
		return l.logPath, ""
	}
	text := string(buf[:n])
	if start > 0 {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	return l.logPath, text
}

// CurrentLogTail reads the active log without creating one.
func CurrentLogTail(maxBytes int) (string, string, bool) {
	if globalLogger == nil || globalLogger.logFile == nil {
		return "", "", false
	}
	path, text := globalLogger.Tail(maxBytes)
	return path, text, true
}

// rotateIfNeeded is a no-op for per-run logging (no rotation during runtime)
// This method is kept for compatibility but does nothing since we use per-run log files
func (l *Logger) rotateIfNeeded() error {
	// Per-run logging: no rotation needed during runtime
	// Each application run gets its own log file
	return nil
}

// Printf logs a formatted message to the session log.
func (l *Logger) Printf(format string, v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Ensure log file is still open
	if l.logFile == nil {
		// Fallback to console only if file is closed
		l.consoleLog.Printf(format, v...)
		return
	}

	// Write to both console and file
	l.fileLog.Printf(format, v...)
}

// Print logs a message to both console and file
func (l *Logger) Print(v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Ensure log file is still open
	if l.logFile == nil {
		// Fallback to console only if file is closed
		l.consoleLog.Print(v...)
		return
	}

	l.fileLog.Print(v...)
}

// Println logs a message with newline to both console and file
func (l *Logger) Println(v ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Ensure log file is still open
	if l.logFile == nil {
		// Fallback to console only if file is closed
		l.consoleLog.Println(v...)
		return
	}

	l.fileLog.Println(v...)
}

// Close closes the log file
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.logFile != nil {
		return l.logFile.Close()
	}
	return nil
}

// Global convenience functions that use the global logger

// Logf logs using the global logger
func Logf(format string, v ...interface{}) {
	GetLogger().Printf(format, v...)
}

// Log logs using the global logger
func Log(v ...interface{}) {
	GetLogger().Print(v...)
}

// Logln logs using the global logger with newline
func Logln(v ...interface{}) {
	GetLogger().Println(v...)
}
