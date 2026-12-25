package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/internal/ipc"

	"github.com/tradalab/scorix/config"
	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

type presence struct {
	asked []string
	pin   []bool
	fail  error
}

func (p *presence) verify(_ context.Context, reason string, allowPIN bool) error {
	p.asked = append(p.asked, reason)
	p.pin = append(p.pin, allowPIN)
	return p.fail
}

func lockedApp(t *testing.T, lock *config.LockConfig) (*App, *presence, *time.Time) {
	t.Helper()
	p := &presence{}
	a, _ := ruledApp(t, Options{Security: &config.SandboxConfig{Lock: lock}, Verify: p.verify})
	now := time.Unix(1_000_000, 0)
	a.lock.now = func() time.Time { return now }
	a.lock.mu.Lock()
	a.lock.last = now
	a.lock.mu.Unlock()
	return a, p, &now
}

func fromWindow() context.Context {
	return caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
}

func TestALockedAppRefusesEverythingButUnlockingAndWindowChrome(t *testing.T) {
	a, p, _ := lockedApp(t, &config.LockConfig{Method: "biometric"})
	if _, err := a.reg.Invoke(fromWindow(), "keys:get", nil); fault.CodeOf(err) != CodeLocked {
		t.Fatalf("an app with security.lock started unlocked: %v", err)
	}
	if _, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", true), "keys:get", nil); fault.CodeOf(err) != CodeLocked {
		t.Fatalf("an agent got through the lock: %v", err)
	}
	for _, name := range []string{"win:minimize", "win:close", "sys:auth:lockState"} {
		if _, err := a.reg.Invoke(fromWindow(), name, nil); fault.CodeOf(err) == CodeLocked {
			t.Fatalf("%s is locked", name)
		}
	}
	p.fail = fault.New("canceled", "the person canceled")
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:unlock", nil); fault.CodeOf(err) != "canceled" {
		t.Fatalf("a canceled prompt: %v", err)
	}
	p.fail = nil
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:unlock", nil); err != nil {
		t.Fatal(err)
	}
	if len(p.pin) != 2 || p.pin[1] {
		t.Fatalf("method biometric let the PIN in: %v", p.pin)
	}
	if _, err := a.reg.Invoke(fromWindow(), "keys:get", nil); err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	a.MCPTool(MCPTool{Name: "unlock", Command: "sys:auth:unlock"})
	if _, err := a.reg.Invoke(mcpCaller(context.Background(), "claude", true), "sys:auth:unlock", nil); fault.CodeOf(err) != fault.CodeDenied {
		t.Fatalf("an agent may unlock once it is offered as a tool: %v", err)
	}
}

func TestTheAppLocksAfterIdleOrOnResumeAndTheCLIIsNotLocked(t *testing.T) {
	a, _, now := lockedApp(t, &config.LockConfig{Idle: "5m", OnResume: true})
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:unlock", nil); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(4 * time.Minute)
	if _, err := a.reg.Invoke(fromWindow(), "keys:get", nil); err != nil {
		t.Fatalf("before idle: %v", err)
	}
	*now = now.Add(4 * time.Minute)
	if _, err := a.reg.Invoke(fromWindow(), "keys:get", nil); err != nil {
		t.Fatalf("use within idle did not count as activity: %v", err)
	}
	*now = now.Add(5 * time.Minute)
	if _, err := a.reg.Invoke(fromWindow(), "keys:get", nil); fault.CodeOf(err) != CodeLocked {
		t.Fatalf("after idle: %v", err)
	}
	if _, err := a.reg.Invoke(caller(context.Background(), kernel.ViaCLI, LocalPrincipal()), "keys:get", nil); err != nil {
		t.Fatalf("the command line is locked: %v", err)
	}
	_, _ = a.reg.Invoke(fromWindow(), "sys:auth:unlock", nil)
	for _, fn := range a.sysHandlers["foreground"] {
		fn()
	}
	if !a.isLocked() {
		t.Fatal("on_resume did not lock")
	}
}

func TestABadIdleIsRefusedAndNoLockMeansUnlocked(t *testing.T) {
	if _, err := New(Options{URL: "scorix://app/index.html", Security: &config.SandboxConfig{Lock: &config.LockConfig{Idle: "soon"}}}); err == nil || !strings.Contains(err.Error(), "idle") {
		t.Fatalf("idle soon: %v", err)
	}
	a, _ := ruledApp(t, Options{})
	if _, err := a.reg.Invoke(fromWindow(), "keys:get", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:lock", nil); fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("lock with no security.lock: %v", err)
	}
}

func TestLocalBioStepUpLastsFiveMinutesForThatProcedureOnly(t *testing.T) {
	a, p, now := lockedApp(t, nil)
	a.Rule("keys:flush", kernel.Rule{Effect: kernel.EffectDestructive, Acr: AcrLocalBio})
	err := func() error { _, err := a.reg.Invoke(fromWindow(), "keys:flush", nil); return err }
	if fault.CodeOf(err()) != fault.CodeStepUp {
		t.Fatalf("before step-up: %v", err())
	}
	step, _ := json.Marshal(map[string]string{"acr": AcrLocalBio, "procedure": "keys:flush"})
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:stepUp", step); err != nil {
		t.Fatal(err)
	}
	if len(p.asked) != 1 || p.pin[0] {
		t.Fatalf("asked %v pin %v", p.asked, p.pin)
	}
	if e := err(); e != nil {
		t.Fatalf("after step-up: %v", e)
	}
	var info kernel.AuthInfo
	a.Command("keys:flush", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		info, _ = kernel.AuthInfoFrom(ctx)
		return nil, nil
	})
	if e := err(); e != nil || info.Acr != AcrLocalBio || !slices.Equal(info.Amr, []string{AmrUserPresence}) {
		t.Fatalf("the handler saw acr %q amr %v (%v), want %q and the RFC 8176 %q", info.Acr, info.Amr, e, AcrLocalBio, AmrUserPresence)
	}
	a.Rule("keys:get", kernel.Rule{Effect: kernel.EffectReadonly, Acr: AcrLocalBio})
	if _, e := a.reg.Invoke(fromWindow(), "keys:get", nil); fault.CodeOf(e) != fault.CodeStepUp {
		t.Fatalf("another procedure rode the step-up: %v", e)
	}
	a.MCPTool(MCPTool{Name: "keys_flush", Command: "keys:flush"})
	if _, e := a.reg.Invoke(mcpCaller(context.Background(), "claude", true), "keys:flush", nil); fault.CodeOf(e) != fault.CodeStepUp {
		t.Fatalf("an agent rode the person's step-up: %v", e)
	}
	*now = now.Add(DefaultStepUp)
	if fault.CodeOf(err()) != fault.CodeStepUp {
		t.Fatalf("after five minutes: %v", err())
	}
	other, _ := json.Marshal(map[string]string{"acr": "mfa", "procedure": "keys:flush"})
	if _, e := a.reg.Invoke(fromWindow(), "sys:auth:stepUp", other); fault.CodeOf(e) != fault.CodeInvalid {
		t.Fatalf("acr mfa on the device: %v", e)
	}
}

func TestWithoutAVerifierTheDeviceSaysItCannotConfirm(t *testing.T) {
	a, _ := ruledApp(t, Options{Security: &config.SandboxConfig{Lock: &config.LockConfig{}}})
	_, err := a.reg.Invoke(fromWindow(), "sys:auth:unlock", nil)
	if fault.CodeOf(err) != fault.CodeUnavailable && !errors.Is(err, context.Canceled) {
		t.Fatalf("unlock with no verifier on desktop: %v", err)
	}
}

func TestTheShellHearsTheAppLockedWhenItGoesIdleWithoutAnotherCall(t *testing.T) {
	a, _, now := lockedApp(t, &config.LockConfig{Idle: "5m"})
	if _, err := a.reg.Invoke(fromWindow(), "sys:auth:unlock", nil); err != nil {
		t.Fatal(err)
	}
	heard := make(chan string, 8)
	id := a.addSender(func(b []byte) { heard <- string(b) })
	defer a.removeSender(id)
	*now = now.Add(6 * time.Minute)
	a.watchIdle()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case b := <-heard:
			if strings.Contains(b, "sys:auth:locked") {
				return
			}
		case <-deadline:
			t.Fatal("going idle locked the app but told no window")
		}
	}
}

func TestAWindowThatNothingCouldUnlockDoesNotStart(t *testing.T) {
	withHeadlessDriver(t)
	a, _ := ruledApp(t, Options{Security: &config.SandboxConfig{Lock: &config.LockConfig{}}})
	if err := a.Run(); err == nil || !strings.Contains(err.Error(), "Options.Verify") {
		t.Fatalf("security.lock without Options.Verify on a desktop: %v", err)
	}
	p := &presence{}
	b, _ := ruledApp(t, Options{Security: &config.SandboxConfig{Lock: &config.LockConfig{}}, Verify: p.verify})
	if err := b.refuseUnopenableLock(); err != nil {
		t.Fatalf("with Options.Verify: %v", err)
	}
}
