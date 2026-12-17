package auth

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestEndingASessionNeedsASignInFromTheLastFifteenMinutes(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	for _, name := range []string{"sys:auth:revoke", "sys:auth:users:revokeSessions"} {
		if got := u.ruleOf(name).MaxAge; got != 15*time.Minute {
			t.Errorf("%s has MaxAge %v, want 15m", name, got)
		}
	}
	_, ana := u.person(t, "ana")
	info, _ := kernel.AuthInfoFrom(ana)
	info.AuthTime = time.Now().Add(-16 * time.Minute)
	stale := kernel.WithAuthInfo(ana, info)
	if _, err := u.call(stale, "sys:auth:revoke", map[string]any{"handle": "0011223344556677"}); fault.CodeOf(err) != fault.CodeStepUp {
		t.Fatalf("ending a session with a 16-minute-old sign-in: %v", err)
	}
	if _, err := u.call(ana, "sys:auth:revoke", map[string]any{"handle": "0011223344556677"}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("ending an unknown session with a fresh sign-in: %v", err)
	}
}
