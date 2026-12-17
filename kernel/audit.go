package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Audit is one call: its transport, Principal (zero when refused before anyone was named),
// Request with PII masked and SECRET fields cleared (Body, already so, when it is JSON),
// duration, error, authorization Decision of note, and the Resource it acted on.
type Audit struct {
	Transport string
	Procedure string
	Principal Principal
	Request   proto.Message
	Body      json.RawMessage
	Duration  time.Duration
	Err       error
	Decision  string
	Resource  Resource
}

// Auditor receives every call whose Rule sets Audit, refused ones included, after it ends.
type Auditor func(ctx context.Context, a Audit)

// LogAudit writes each Audit as one "audit" line to l.
func LogAudit(l *slog.Logger) Auditor {
	return func(ctx context.Context, a Audit) {
		principal := ""
		if a.Principal.Kind != "" {
			principal = string(a.Principal.Kind) + ":" + a.Principal.ID
		}
		attrs := []slog.Attr{
			slog.String("transport", a.Transport), slog.String("procedure", a.Procedure), slog.String("principal", principal),
			slog.Duration("duration", a.Duration), slog.Bool("ok", a.Err == nil),
		}
		if body := a.RequestJSON(); body != "" {
			attrs = append(attrs, slog.String("request", body))
		}
		if a.Err != nil {
			attrs = append(attrs, slog.String("error", a.Err.Error()))
		}
		if a.Decision != "" {
			attrs = append(attrs, slog.String("decision", a.Decision))
		}
		if a.Resource.Type != "" {
			attrs = append(attrs, slog.String("resource", a.Resource.Type+":"+a.Resource.ID))
		}
		l.LogAttrs(ctx, slog.LevelInfo, "audit", attrs...)
	}
}

// RequestJSON is the request as compact JSON: Request marshalled as is, else Body; empty for none.
func (a Audit) RequestJSON() string {
	b := []byte(a.Body)
	if a.Request != nil {
		var err error
		if b, err = protojson.Marshal(a.Request); err != nil {
			return ""
		}
	}
	var compact bytes.Buffer
	if len(b) == 0 || json.Compact(&compact, b) != nil {
		return ""
	}
	return compact.String()
}
