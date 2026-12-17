//go:build !windows && !plan9

package auditlog

import (
	"context"
	"encoding/json"
	"log/syslog"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/observe"
)

type syslogSink struct{ w *syslog.Writer }

func openSyslog() (Sink, error) {
	w, err := syslog.New(syslog.LOG_AUTHPRIV|syslog.LOG_NOTICE, "scorix-audit")
	if err != nil {
		return nil, err
	}
	return syslogSink{w: w}, nil
}

func (s syslogSink) Write(ctx context.Context, r identity.AuditRecord) {
	b, err := json.Marshal(sinkLine{Audit: r})
	if err != nil {
		return
	}
	if err := s.w.Notice(string(b)); err != nil {
		observe.Log(ctx).Warn("identity: syslog refused an audit record", "err", err)
	}
}
