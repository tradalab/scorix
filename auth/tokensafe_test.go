package auth

import (
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/apptest"
	"github.com/tradalab/scorix/kernel"
)

var sessionOnlyRules = []string{"sys:auth:logout", "sys:auth:notices:read"}

func TestEveryAuthRuleWithoutAPermissionIsSafeForALimitedToken(t *testing.T) {
	bare, err := app.New(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	core := apptest.Names(bare)
	u := resourceDocApp(t, app.Options{})
	ana, _ := u.person(t, "ana", "viewer")
	token := u.token(t, ana.ID, "doc.read")
	checked := 0
	for _, name := range apptest.Names(u.App) {
		if slices.Contains(core, name) || !strings.HasPrefix(name, "sys:auth:") {
			continue
		}
		r := apptest.RuleOf(u.App, name)
		if r.Permission != "" || r.Effect == kernel.EffectReadonly {
			continue
		}
		checked++
		_, err := u.call(token, name, map[string]any{})
		switch {
		case r.MaxAge > 0:
			if fault.CodeOf(err) != fault.CodeStepUp {
				t.Errorf("%s asks for a recent sign-in, which a token never has, yet answered %v", name, err)
			}
		case slices.Contains(sessionOnlyRules, name):
			if fault.CodeOf(err) != fault.CodeInvalid || !strings.Contains(err.Error(), "web session") {
				t.Errorf("%s acts on the caller's web session, yet a token got %v", name, err)
			}
		default:
			t.Errorf("%s changes state with no permission, no max_age and no web session check, so a token limited to doc.read may call it: %+v", name, r)
		}
	}
	if checked == 0 {
		t.Fatal("no auth rule without a permission was checked")
	}
}
