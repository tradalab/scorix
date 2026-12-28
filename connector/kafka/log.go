package kafka

import (
	"context"
	"log/slog"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/tradalab/scorix/observe"
)

type clientLog struct{ ctx context.Context }

func (clientLog) Level() kgo.LogLevel { return kgo.LogLevelWarn }

func (l clientLog) Log(level kgo.LogLevel, msg string, keyvals ...any) {
	at := slog.LevelWarn
	if level == kgo.LogLevelError {
		at = slog.LevelError
	}
	observe.Log(l.ctx).Log(l.ctx, at, "kafka: "+msg, keyvals...)
}

func (p *partition) log(r *Record) *slog.Logger {
	return observe.Log(p.ctx).With("group", p.c.opt.Group, "topic", r.Topic, "partition", r.Partition, "offset", r.Offset)
}
