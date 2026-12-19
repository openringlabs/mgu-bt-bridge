package main

import (
	"fmt"
	"log"
	"strings"
	"sync/atomic"
)

// LogLevel controls verbosity across mgu-bt-bridge subsystems.
type LogLevel int32

const (
	LevelError LogLevel = iota
	LevelWarn
	LevelInfo
	LevelDebug
	LevelTrace
)

// Default tests and CLI runs start at LevelInfo unless configured otherwise.
var activeLogLevel atomic.Int32

func init() {
	activeLogLevel.Store(int32(LevelInfo))
}

func (l LogLevel) String() string {
	switch l {
	case LevelError:
		return "error"
	case LevelWarn:
		return "warn"
	case LevelInfo:
		return "info"
	case LevelDebug:
		return "debug"
	case LevelTrace:
		return "trace"
	default:
		return "info"
	}
}

func parseLogLevel(s string) (LogLevel, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "error", "err":
		return LevelError, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "info", "":
		return LevelInfo, nil
	case "debug", "dbg":
		return LevelDebug, nil
	case "trace":
		return LevelTrace, nil
	default:
		return LevelInfo, fmt.Errorf("invalid log level %q (expected error|warn|info|debug|trace)", s)
	}
}

func resolveEffectiveLogLevel(levelFlag string, verboseFlag bool) (LogLevel, error) {
	lvl, err := parseLogLevel(levelFlag)
	if err != nil {
		return LevelInfo, err
	}
	if verboseFlag && lvl < LevelDebug {
		return LevelDebug, nil
	}
	return lvl, nil
}

func setLogLevel(lvl LogLevel) {
	activeLogLevel.Store(int32(lvl))
}

func getLogLevel() LogLevel {
	return LogLevel(activeLogLevel.Load())
}

func logEnabled(lvl LogLevel) bool {
	return getLogLevel() >= lvl
}

func logErrorf(format string, args ...any) {
	if logEnabled(LevelError) {
		log.Printf(format, args...)
	}
}

func logWarnf(format string, args ...any) {
	if logEnabled(LevelWarn) {
		log.Printf(format, args...)
	}
}

func logInfof(format string, args ...any) {
	if logEnabled(LevelInfo) {
		log.Printf(format, args...)
	}
}

func logDebugf(format string, args ...any) {
	if logEnabled(LevelDebug) {
		log.Printf(format, args...)
	}
}

func logTracef(format string, args ...any) {
	if logEnabled(LevelTrace) {
		log.Printf(format, args...)
	}
}
