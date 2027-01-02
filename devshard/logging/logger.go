package logging

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"reflect"
	"strings"
	"sync/atomic"

	commonobs "common/observability"
)

// See README.md, "logging".
type Logger interface {
	Info(msg string, keyvals ...any)
	Error(msg string, keyvals ...any)
	Warn(msg string, keyvals ...any)
	Debug(msg string, keyvals ...any)
}

var current Logger = &slogLogger{}

var structuredStages atomic.Bool

func SetLogger(l Logger) { current = l }

func Info(msg string, keyvals ...any)  { current.Info(msg, keyvals...) }
func Error(msg string, keyvals ...any) { current.Error(msg, keyvals...) }
func Warn(msg string, keyvals ...any)  { current.Warn(msg, keyvals...) }
func Debug(msg string, keyvals ...any) { current.Debug(msg, keyvals...) }

func InfoCtx(ctx context.Context, msg string, keyvals ...any) {
	if l, ok := current.(interface {
		InfoContext(context.Context, string, ...any)
	}); ok {
		l.InfoContext(ctx, msg, keyvals...)
		return
	}
	current.Info(msg, keyvals...)
}
func ErrorCtx(ctx context.Context, msg string, keyvals ...any) {
	if l, ok := current.(interface {
		ErrorContext(context.Context, string, ...any)
	}); ok {
		l.ErrorContext(ctx, msg, keyvals...)
		return
	}
	current.Error(msg, keyvals...)
}
func WarnCtx(ctx context.Context, msg string, keyvals ...any) {
	if l, ok := current.(interface {
		WarnContext(context.Context, string, ...any)
	}); ok {
		l.WarnContext(ctx, msg, keyvals...)
		return
	}
	current.Warn(msg, keyvals...)
}
func DebugCtx(ctx context.Context, msg string, keyvals ...any) {
	if l, ok := current.(interface {
		DebugContext(context.Context, string, ...any)
	}); ok {
		l.DebugContext(ctx, msg, keyvals...)
		return
	}
	current.Debug(msg, keyvals...)
}

type slogLogger struct{}

func (s *slogLogger) Info(msg string, kv ...any)  { slog.Info(msg, kv...) }
func (s *slogLogger) Error(msg string, kv ...any) { slog.Error(msg, kv...) }
func (s *slogLogger) Warn(msg string, kv ...any)  { slog.Warn(msg, kv...) }
func (s *slogLogger) Debug(msg string, kv ...any) { slog.Debug(msg, kv...) }
func (s *slogLogger) InfoContext(ctx context.Context, msg string, kv ...any) {
	slog.InfoContext(ctx, msg, kv...)
}
func (s *slogLogger) ErrorContext(ctx context.Context, msg string, kv ...any) {
	slog.ErrorContext(ctx, msg, kv...)
}
func (s *slogLogger) WarnContext(ctx context.Context, msg string, kv ...any) {
	slog.WarnContext(ctx, msg, kv...)
}
func (s *slogLogger) DebugContext(ctx context.Context, msg string, kv ...any) {
	slog.DebugContext(ctx, msg, kv...)
}

func NewSlogAdapter(prefixKV ...any) Logger {
	dup := make([]any, len(prefixKV))
	copy(dup, prefixKV)
	return &prefixedSlogLogger{prefix: dup}
}

type prefixedSlogLogger struct {
	prefix []any
}

func (p *prefixedSlogLogger) merge(kv []any) []any {
	out := make([]any, 0, len(p.prefix)+len(kv))
	out = append(out, p.prefix...)
	out = append(out, kv...)
	return out
}

func (p *prefixedSlogLogger) Info(msg string, kv ...any)  { slog.Info(msg, p.merge(kv)...) }
func (p *prefixedSlogLogger) Error(msg string, kv ...any) { slog.Error(msg, p.merge(kv)...) }
func (p *prefixedSlogLogger) Warn(msg string, kv ...any)  { slog.Warn(msg, p.merge(kv)...) }
func (p *prefixedSlogLogger) Debug(msg string, kv ...any) { slog.Debug(msg, p.merge(kv)...) }
func (p *prefixedSlogLogger) InfoContext(ctx context.Context, msg string, kv ...any) {
	slog.InfoContext(ctx, msg, p.merge(kv)...)
}
func (p *prefixedSlogLogger) ErrorContext(ctx context.Context, msg string, kv ...any) {
	slog.ErrorContext(ctx, msg, p.merge(kv)...)
}
func (p *prefixedSlogLogger) WarnContext(ctx context.Context, msg string, kv ...any) {
	slog.WarnContext(ctx, msg, p.merge(kv)...)
}
func (p *prefixedSlogLogger) DebugContext(ctx context.Context, msg string, kv ...any) {
	slog.DebugContext(ctx, msg, p.merge(kv)...)
}

type ContextLogger interface {
	InfoContext(ctx context.Context, msg string, kv ...any)
}

func WithRequestID(ctx context.Context, ids ...string) (context.Context, string) {
	return commonobs.WithRequestID(ctx, ids...)
}

func SetRequestID(ctx context.Context, id string) context.Context {
	return commonobs.SetRequestID(ctx, id)
}

func RequestID(ctx context.Context) (string, bool) {
	return commonobs.RequestID(ctx)
}

// See README.md, "Stage lines and request identifiers".
func Stage(ctx context.Context, stage string, kv ...any) {
	if structuredStages.Load() || commonobs.IsJSONLogFormat() {
		fields := stageFields(ctx, stage, kv)
		if l, ok := current.(ContextLogger); ok {
			l.InfoContext(ctx, stage, fields...)
			return
		}
		if _, isDefault := current.(*slogLogger); !isDefault {
			current.Info(stage, fields...)
			return
		}
		slog.InfoContext(ctx, stage, fields...)
		return
	}
	fields := make([]string, 0, 2+len(kv)/2)
	if id, ok := RequestID(ctx); ok {
		fields = append(fields, "request="+id)
	}
	fields = append(fields, "stage="+stage)
	for i := 0; i < len(kv); i += 2 {
		fields = append(fields, stageKey(kv, i)+"="+sanitize(stageValue(kv, i)))
	}
	log.Print(strings.Join(fields, " "))
}

func stageFields(ctx context.Context, stage string, kv []any) []any {
	fields := make([]any, 0, 4+len(kv))
	if id, ok := RequestID(ctx); ok {
		fields = append(fields, "request", id)
	}
	fields = append(fields, "stage", stage)
	for i := 0; i < len(kv); i += 2 {
		fields = append(fields, stageKey(kv, i), stageAttr(kv, i))
	}
	return fields
}

func stageAttr(kv []any, i int) any {
	if i+1 >= len(kv) {
		return "<missing>"
	}
	v := kv[i+1]
	if v == nil {
		return "<nil>"
	}
	switch reflect.TypeOf(v).Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func stageKey(kv []any, i int) string {
	if s, ok := kv[i].(string); ok && s != "" {
		return s
	}
	return fmt.Sprintf("field_%d", i)
}

func stageValue(kv []any, i int) string {
	if i+1 >= len(kv) {
		return "<missing>"
	}
	return fmt.Sprint(kv[i+1])
}

func sanitize(v string) string {
	if v == "" {
		return `""`
	}
	if strings.ContainsAny(v, " \t\n\r\"") {
		return fmt.Sprintf("%q", v)
	}
	return v
}
