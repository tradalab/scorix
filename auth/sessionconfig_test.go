package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/app"
)

func TestSessionLimitsComeFromTheEnvironment(t *testing.T) {
	env := map[string]string{"SCORIX_WEB_SESSION_IDLE": "30m", "SCORIX_WEB_SESSION_ABSOLUTE": "12h"}
	c, err := webAuthFrom(func(k string) string { return env[k] }, nil)
	if err != nil || c.SessionIdle != 30*time.Minute || c.SessionAbsolute != 12*time.Hour {
		t.Fatalf("%v %v %v", c.SessionIdle, c.SessionAbsolute, err)
	}
	for _, bad := range []map[string]string{
		{"SCORIX_WEB_SESSION_IDLE": "eight hours"},
		{"SCORIX_WEB_SESSION_ABSOLUTE": "0s"},
		{"SCORIX_WEB_SESSION_IDLE": "-1h"},
		{"SCORIX_WEB_SESSION_IDLE": "2h", "SCORIX_WEB_SESSION_ABSOLUTE": "1h"},
	} {
		if _, err := webAuthFrom(func(k string) string { return bad[k] }, nil); err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_SESSION_") {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

func TestTheSessionLimitsReachTheSessions(t *testing.T) {
	a, err := newAppWith(app.Options{URL: "scorix://app/index.html"}, Options{Web: &WebAuth{SessionIdle: time.Hour, SessionAbsolute: 48 * time.Hour, MFAACR: "aal2"}})
	if err != nil {
		t.Fatal(err)
	}
	s := a.web().sessions
	if s.Idle != time.Hour || s.Absolute != 48*time.Hour || s.MFAACR != "aal2" {
		t.Fatalf("sessions: idle %v absolute %v mfa acr %q", s.Idle, s.Absolute, s.MFAACR)
	}
}
