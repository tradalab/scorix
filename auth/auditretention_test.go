package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
)

func TestAuditRetentionIsATypedSettingFilledFromTheEnvironment(t *testing.T) {
	env := func(v string) func(string) string {
		return func(name string) string {
			if name == "SCORIX_AUDIT_RETENTION" {
				return v
			}
			return ""
		}
	}
	c, err := webAuthFrom(env("400"), nil)
	if err != nil || c.AuditRetention != 400*24*time.Hour || c.auditRetention() != 400*24*time.Hour {
		t.Fatalf("SCORIX_AUDIT_RETENTION=400 gave %v, %v", c.AuditRetention, err)
	}
	if c, err := webAuthFrom(env(""), nil); err != nil || c.auditRetention() != identity.DefaultAuditRetention {
		t.Fatalf("unset gave %v, %v; want the 90 day default", c.auditRetention(), err)
	}
	for _, bad := range []string{"0", "-3", "90d"} {
		if _, err := webAuthFrom(env(bad), nil); err == nil || !strings.Contains(err.Error(), "SCORIX_AUDIT_RETENTION") {
			t.Errorf("SCORIX_AUDIT_RETENTION=%s: %v; want an error naming it", bad, err)
		}
	}
	if err := (WebAuth{AuditRetention: -time.Hour}).validate(); err == nil || !strings.Contains(err.Error(), "AuditRetention") {
		t.Errorf("a negative AuditRetention in Options.Web: %v", err)
	}
}
