package auth

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/app"
	pb "github.com/tradalab/scorix/auth/authpb"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/apptest"
	"github.com/tradalab/scorix/kernel"
)

func TestEveryMutatingAuthCommandDeclaresWhatItActsOn(t *testing.T) {
	bare, err := app.New(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	core := apptest.Names(bare)
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	checked := 0
	for _, name := range apptest.Names(u.App) {
		if slices.Contains(core, name) || !strings.HasPrefix(name, "sys:auth:") || apptest.RuleOf(u.App, name).Effect == kernel.EffectReadonly {
			continue
		}
		checked++
		if !u.targets[name] {
			t.Errorf("%s changes state but declares no target, so no policy decides who it may act on", name)
		}
	}
	if checked < 20 {
		t.Fatalf("only %d mutating auth commands were checked", checked)
	}
}

func TestEveryAdminCommandRefusesAnEmptyTargetBeforeActing(t *testing.T) {
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	root := u.admin(t, "root")
	for _, name := range apptest.Names(u.App) {
		r := apptest.RuleOf(u.App, name)
		if !strings.HasPrefix(name, "sys:auth:") || r.Effect == kernel.EffectReadonly || r.Permission == "" {
			continue
		}
		_, err := u.call(root, name, map[string]any{})
		if c := fault.CodeOf(err); c != fault.CodeInvalid && c != fault.CodeNotFound {
			t.Errorf("%s with no target answered %v, want invalid or not found", name, err)
		}
	}
}

func TestAMutatingUserCommandWithoutATargetDoesNotRegister(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "declares no target") {
			t.Fatalf("recover = %v", r)
		}
	}()
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	registerUserCommand(u.appAuth, func() *pb.ClearUserThrottleRequest { return &pb.ClearUserThrottleRequest{} },
		userCommand[*pb.ClearUserThrottleRequest]{name: "sys:auth:test:nothing", rule: kernel.Rule{Effect: kernel.EffectMutating}})
}
