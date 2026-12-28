package logging

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

var (
	reSk        = regexp.MustCompile(`sk-[A-Za-z0-9_\-]{8,}`)
	reGhp       = regexp.MustCompile(`ghp_[A-Za-z0-9]{16,}`)
	reGithubPat = regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)
	reBearer    = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]{8,}`)
	reAWS       = regexp.MustCompile(`AKIA[0-9A-Z]{16}`)
	reURLParam  = regexp.MustCompile(`(?i)([?&](?:token|key|secret|api_key)=)[^&\s]+`)
)

// Redact 对字符串中的敏感凭证做掩码。
func Redact(s string) string {
	s = reSk.ReplaceAllString(s, "sk-****")
	s = reGhp.ReplaceAllString(s, "ghp_****")
	s = reGithubPat.ReplaceAllString(s, "github_pat_****")
	s = reBearer.ReplaceAllString(s, "${1}****")
	s = reAWS.ReplaceAllString(s, "AKIA****")
	s = reURLParam.ReplaceAllString(s, "${1}****")
	return s
}

func isSensitiveKey(key string) bool {
	k := strings.ToLower(key)
	switch k {
	case "authorization", "api_key", "apikey", "x-api-key", "token", "secret",
		"password", "passwd", "credential", "credentials", "byok", "byok_api_key",
		"github_token", "webhook_secret", "github_webhook_secret":
		return true
	}
	return strings.Contains(k, "secret") ||
		strings.Contains(k, "password") ||
		strings.Contains(k, "api_key") ||
		strings.Contains(k, "apikey") ||
		strings.Contains(k, "authorization") ||
		strings.HasSuffix(k, "_token") ||
		strings.HasSuffix(k, "token")
}

func redactAttr(a slog.Attr) slog.Attr {
	a.Value = a.Value.Resolve()
	if isSensitiveKey(a.Key) {
		return slog.String(a.Key, "****")
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(a.Value.String()))
	case slog.KindGroup:
		attrs := a.Value.Group()
		redacted := make([]any, 0, len(attrs))
		for _, ga := range attrs {
			redacted = append(redacted, redactAttr(ga))
		}
		return slog.Group(a.Key, redacted...)
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok && err != nil {
			return slog.String(a.Key, Redact(err.Error()))
		}
	}
	return a
}

// Handler 包装任意 slog.Handler，在输出前自动脱敏消息与属性。
type Handler struct {
	next slog.Handler
}

func NewHandler(next slog.Handler) *Handler {
	return &Handler{next: next}
}

func (h *Handler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	nr := slog.NewRecord(r.Time, r.Level, Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		nr.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, nr)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		redacted = append(redacted, redactAttr(a))
	}
	return &Handler{next: h.next.WithAttrs(redacted)}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{next: h.next.WithGroup(name)}
}

func parseLevel(level string) slog.Level {
	switch strings.ToLower(level) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// New 创建带全局脱敏的统一 slog.Logger。
func New(level string, out io.Writer) *slog.Logger {
	if out == nil {
		out = os.Stdout
	}
	base := slog.NewJSONHandler(out, &slog.HandlerOptions{Level: parseLevel(level)})
	return slog.New(NewHandler(base))
}
