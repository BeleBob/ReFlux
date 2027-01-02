// Package logger is ReFlux's replacement for olcRTC's logger in the ported
// carriers (their engines and media channels): it maps their logging calls
// onto the core's logging (utils). Info lines always go out, debug lines at the
// operational debug level (-d) and traces at the hexdump level (-ddd), so a
// node or a client with debug on shows the carrier's own view of a session.
//
// The ported call sites keep the upstream names (Debugf, Infof, Warnf,
// Verbosef, NewPionLoggerFactory and friends) so the code stays close to the
// files it was adapted from (see NOTICE.md).
package logger

import (
	"fmt"

	"github.com/pion/logging"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// Info logs an informational message.
func Info(v ...any) { utils.Infof("%s", fmt.Sprint(v...)) }

// Infof logs a formatted informational message.
func Infof(format string, v ...any) { utils.Infof(format, v...) }

// Warn logs a warning message.
func Warn(v ...any) { utils.Infof("%s", fmt.Sprint(v...)) }

// Warnf logs a formatted warning message.
func Warnf(format string, v ...any) { utils.Infof(format, v...) }

// Error logs an error message.
func Error(v ...any) { utils.Infof("%s", fmt.Sprint(v...)) }

// Errorf logs a formatted error message.
func Errorf(format string, v ...any) { utils.Infof(format, v...) }

// Debugf logs a formatted debug message at the operational debug level.
func Debugf(format string, v ...any) { utils.Debugf(format, v...) }

// Verbosef logs a formatted trace message at the hexdump level.
func Verbosef(format string, v ...any) { utils.Verbosef(format, v...) }

// IsVerbose reports whether traces are logged.
func IsVerbose() bool { return utils.Level() >= utils.LevelHexdump }

// SetVerbose is kept for call sites that toggle the upstream flag; ReFlux
// decides by its own debug level, so this is a no-op.
func SetVerbose(bool) {}

// PionLoggerFactory routes pion's own logging through ReFlux's debug log:
// pion is chatty, so every level is a debug line (the engine's own state
// logs say the same thing more clearly).
type PionLoggerFactory struct {
	mask func(string) string
}

// NewPionLoggerFactory creates the pion logger factory.
func NewPionLoggerFactory() logging.LoggerFactory { return &PionLoggerFactory{} }

// NewMaskedPionLoggerFactory is NewPionLoggerFactory with every line put
// through mask before it is written.
func NewMaskedPionLoggerFactory(mask func(string) string) logging.LoggerFactory {
	return &PionLoggerFactory{mask: mask}
}

// NewLogger creates a logger for the given pion scope.
func (f *PionLoggerFactory) NewLogger(scope string) logging.LeveledLogger {
	return &pionLeveledLogger{scope: scope, mask: f.mask}
}

type pionLeveledLogger struct {
	scope string
	mask  func(string) string
}

func (l *pionLeveledLogger) write(level, msg string) {
	if l.mask != nil {
		msg = l.mask(msg)
	}
	utils.Debugf("[pion %s] %s: %s", l.scope, level, msg)
}

func (l *pionLeveledLogger) Trace(msg string) { l.write("TRACE", msg) }
func (l *pionLeveledLogger) Tracef(format string, args ...any) {
	l.write("TRACE", fmt.Sprintf(format, args...))
}
func (l *pionLeveledLogger) Debug(msg string) { l.write("DEBUG", msg) }
func (l *pionLeveledLogger) Debugf(format string, args ...any) {
	l.write("DEBUG", fmt.Sprintf(format, args...))
}
func (l *pionLeveledLogger) Info(msg string) { l.write("INFO", msg) }
func (l *pionLeveledLogger) Infof(format string, args ...any) {
	l.write("INFO", fmt.Sprintf(format, args...))
}
func (l *pionLeveledLogger) Warn(msg string) { l.write("WARN", msg) }
func (l *pionLeveledLogger) Warnf(format string, args ...any) {
	l.write("WARN", fmt.Sprintf(format, args...))
}
func (l *pionLeveledLogger) Error(msg string) { l.write("ERROR", msg) }
func (l *pionLeveledLogger) Errorf(format string, args ...any) {
	l.write("ERROR", fmt.Sprintf(format, args...))
}
