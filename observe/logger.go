package observe

import (
	"context"
	"log/slog"
)

// Logger is the logging surface a host supplies. It is the smallest leveled
// interface that carries structured key/value pairs, so zap, logrus, zerolog
// or a test's t.Logf all adapt in a few lines. The harness itself speaks
// *slog.Logger; ToSlog bridges anything implementing this interface into it.
type Logger interface {
	Debug(msg string, keyvals ...any)
	Info(msg string, keyvals ...any)
	Warn(msg string, keyvals ...any)
	Error(msg string, keyvals ...any)
}

// NopLogger discards everything.
func NopLogger() Logger { return nopLog{} }

type nopLog struct{}

func (nopLog) Debug(string, ...any) {}
func (nopLog) Info(string, ...any)  {}
func (nopLog) Warn(string, ...any)  {}
func (nopLog) Error(string, ...any) {}

// FromSlog adapts a *slog.Logger to Logger.
func FromSlog(l *slog.Logger) Logger { return slogAdapter{l} }

type slogAdapter struct{ l *slog.Logger }

func (a slogAdapter) Debug(msg string, kv ...any) { a.l.Debug(msg, kv...) }
func (a slogAdapter) Info(msg string, kv ...any)  { a.l.Info(msg, kv...) }
func (a slogAdapter) Warn(msg string, kv ...any)  { a.l.Warn(msg, kv...) }
func (a slogAdapter) Error(msg string, kv ...any) { a.l.Error(msg, kv...) }

// ToSlog bridges a Logger into the *slog.Logger the harness's Session takes:
//
//	session, _ := harness.NewSession(ctx, harness.Setup{
//		Logger: observe.ToSlog(myLogger),
//		...
//	}, budget)
func ToSlog(l Logger) *slog.Logger {
	return slog.New(&bridge{sink: l})
}

// bridge implements slog.Handler on top of Logger. Attrs added by With are
// carried and prepended; groups become key prefixes, which loses slog's
// nesting but keeps every value visible in a flat logger.
type bridge struct {
	sink   Logger
	prefix string
	attrs  []any
}

func (b *bridge) Enabled(context.Context, slog.Level) bool { return true }

func (b *bridge) Handle(_ context.Context, rec slog.Record) error {
	kv := make([]any, 0, len(b.attrs)+2*rec.NumAttrs())
	kv = append(kv, b.attrs...)
	rec.Attrs(func(a slog.Attr) bool {
		kv = append(kv, b.prefix+a.Key, a.Value.Any())
		return true
	})
	switch {
	case rec.Level >= slog.LevelError:
		b.sink.Error(rec.Message, kv...)
	case rec.Level >= slog.LevelWarn:
		b.sink.Warn(rec.Message, kv...)
	case rec.Level >= slog.LevelInfo:
		b.sink.Info(rec.Message, kv...)
	default:
		b.sink.Debug(rec.Message, kv...)
	}
	return nil
}

func (b *bridge) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := &bridge{sink: b.sink, prefix: b.prefix}
	next.attrs = append(append([]any{}, b.attrs...), flatten(b.prefix, attrs)...)
	return next
}

func (b *bridge) WithGroup(name string) slog.Handler {
	return &bridge{sink: b.sink, prefix: b.prefix + name + ".", attrs: b.attrs}
}

func flatten(prefix string, attrs []slog.Attr) []any {
	out := make([]any, 0, 2*len(attrs))
	for _, a := range attrs {
		out = append(out, prefix+a.Key, a.Value.Any())
	}
	return out
}
