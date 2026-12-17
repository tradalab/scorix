//go:build windows || plan9

package auditlog

import "errors"

func openSyslog() (Sink, error) {
	return nil, errors.New("scorix: SCORIX_AUDIT_SINK=syslog needs a syslog, which this OS has none of; use stdout-json")
}
