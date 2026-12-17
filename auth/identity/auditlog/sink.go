package auditlog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/observe"
)

// Sink receives each audit record after it is stored, such as for a SIEM; it must not block long.
type Sink interface {
	Write(ctx context.Context, r identity.AuditRecord)
}

// The values of EnvSink.
const (
	SinkStdoutJSON = "stdout-json"
	SinkSyslog     = "syslog"
)

// EnvSink names where audit records also go: SinkStdoutJSON or SinkSyslog.
const EnvSink = "SCORIX_AUDIT_SINK"

// OpenSink is the Sink name says, nil for "". SinkSyslog fails where the OS has no syslog.
func OpenSink(name string) (Sink, error) {
	switch name {
	case "":
		return nil, nil
	case SinkStdoutJSON:
		return JSONSink(os.Stdout), nil
	case SinkSyslog:
		return openSyslog()
	}
	return nil, fmt.Errorf("scorix: %s is %q; set %s, %s or leave it unset", EnvSink, name, SinkStdoutJSON, SinkSyslog)
}

type jsonSink struct {
	mu sync.Mutex
	w  io.Writer
}

// JSONSink writes each record to w as one JSON object per line, under the key "scorix_audit".
func JSONSink(w io.Writer) Sink { return &jsonSink{w: w} }

func (s *jsonSink) Write(ctx context.Context, r identity.AuditRecord) {
	b, err := json.Marshal(sinkLine{Audit: r})
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.w.Write(append(b, '\n')); err != nil {
		observe.Log(ctx).Warn("identity: the audit sink refused a record", "err", err)
	}
}

type sinkLine struct {
	Audit identity.AuditRecord `json:"scorix_audit"`
}
