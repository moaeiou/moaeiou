package miolog

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/service"
)

// Only the embedded Mio packages use this logger. Leave the process slog default alone.
type sink struct {
	log.Factory
	log.ContextLogger
}

var current atomic.Pointer[sink]

func Configure(ctx context.Context) {
	f := service.FromContext[log.Factory](ctx)
	if f != nil {
		current.Store(&sink{f, f.Logger()})
	}
}

func enabled(level log.Level) log.ContextLogger {
	f := current.Load()
	if f == nil || f.Level() < level {
		return nil
	}
	return f.ContextLogger
}

func DebugEnabled(context.Context) bool { return enabled(log.LevelDebug) != nil }

func message(msg string, args []any) string {
	if len(args) == 0 {
		return msg
	}
	var b strings.Builder
	b.WriteString(msg)
	for len(args) >= 2 {
		fmt.Fprintf(&b, " %v=%v", args[0], args[1])
		args = args[2:]
	}
	if len(args) > 0 {
		fmt.Fprint(&b, " ", args[0])
	}
	return b.String()
}

func Debug(msg string, args ...any) {
	if l := enabled(log.LevelDebug); l != nil {
		l.Debug(message(msg, args))
	}
}

func Info(msg string, args ...any) { InfoContext(context.Background(), msg, args...) }

func InfoContext(ctx context.Context, msg string, args ...any) {
	if l := enabled(log.LevelInfo); l != nil {
		l.InfoContext(ctx, message(msg, args))
	}
}

func Warn(msg string, args ...any) { WarnContext(context.Background(), msg, args...) }

func WarnContext(ctx context.Context, msg string, args ...any) {
	if l := enabled(log.LevelWarn); l != nil {
		l.WarnContext(ctx, message(msg, args))
	}
}

func Error(msg string, args ...any) {
	if l := enabled(log.LevelError); l != nil {
		l.Error(message(msg, args))
	}
}
