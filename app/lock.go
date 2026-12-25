package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/internal/nativecall"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/native"
	"github.com/tradalab/scorix/window"
)

// CodeLocked is the fault every command but unlocking gets while the app is locked.
const CodeLocked = "locked"

// AcrLocalBio is the acr a Rule names to make the person at the device confirm with the
// biometric prompt; one confirmation lasts Lifetimes.StepUp for that procedure.
const AcrLocalBio = "local-bio"

// AmrUserPresence is the RFC 8176 method a confirmation at the device adds to the call's amr.
const AmrUserPresence = "user"

var openWhileLocked = map[string]bool{
	"sys:auth:unlock":    true,
	"sys:auth:lockState": true,
	"sys:auth:me":        true,
	"win:minimize":       true,
	"win:close":          true,
	"win:hide":           true,
	"win:show":           true,
	"win:focus":          true,
	"win:isMaximized":    true,
	"win:toggleMaximize": true,
	"win:startDrag":      true,
	"win:setTheme":       true,
	"win:screens":        true,
}

type appLock struct {
	mu       sync.Mutex
	idle     time.Duration
	onResume bool
	allowPIN bool
	locked   bool
	last     time.Time
	stepUps  map[string]time.Time
	now      func() time.Time

	idleTimer *time.Timer
}

func (l *appLock) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now().Round(0)
}

func (a *App) registerLock() error {
	l := &appLock{stepUps: map[string]time.Time{}, allowPIN: true}
	if cfg := a.cfg.Security.Lock; cfg != nil {
		if cfg.Idle != "" {
			d, err := time.ParseDuration(cfg.Idle)
			if err != nil || d <= 0 {
				return fmt.Errorf("app: security.lock.idle %q is not a positive duration such as 5m", cfg.Idle)
			}
			l.idle = d
		}
		l.onResume = cfg.OnResume
		l.allowPIN = cfg.Method != "biometric"
		l.locked = true
	}
	l.last = l.clock()
	a.lock = l
	if l.idle > 0 {
		l.idleTimer = time.AfterFunc(l.idle, a.watchIdle)
	}
	if l.onResume {
		for _, evt := range []window.RuntimeEvent{window.RuntimeResume, window.RuntimeForeground} {
			a.OnSystemEvent(evt, func() { a.lockNow() })
		}
	}
	a.reg.Command("sys:auth:lockState", func(context.Context, json.RawMessage, ipc.Stream) (any, error) {
		return map[string]any{"locked": a.isLocked(), "enabled": a.cfg.Security.Lock != nil}, nil
	})
	a.reg.Command("sys:auth:lock", func(context.Context, json.RawMessage, ipc.Stream) (any, error) {
		if a.cfg.Security.Lock == nil {
			return nil, fault.New(fault.CodeInvalid, "this app has no security.lock")
		}
		a.lockNow()
		return nil, nil
	})
	a.reg.Command("sys:auth:unlock", func(ctx context.Context, _ json.RawMessage, _ ipc.Stream) (any, error) {
		if !a.isLocked() {
			return nil, nil
		}
		if err := a.verify(ctx, "Unlock "+a.cfg.App.Name, l.allowPIN); err != nil {
			return nil, err
		}
		l.mu.Lock()
		l.locked, l.last = false, l.clock()
		l.mu.Unlock()
		if l.idleTimer != nil {
			l.idleTimer.Reset(l.idle)
		}
		a.Emit("sys:auth:unlocked", nil)
		return nil, nil
	})
	a.reg.Command("sys:auth:stepUp", func(ctx context.Context, raw json.RawMessage, _ ipc.Stream) (any, error) {
		var req struct {
			Acr       string `json:"acr"`
			Procedure string `json:"procedure"`
		}
		if err := json.Unmarshal(raw, &req); err != nil || req.Procedure == "" {
			return nil, fault.New(fault.CodeInvalid, "stepUp takes {acr, procedure}")
		}
		if req.Acr != AcrLocalBio {
			return nil, fault.Errorf(fault.CodeInvalid, "only %s is confirmed on the device; follow the error's login URL for %q", AcrLocalBio, req.Acr)
		}
		if err := a.verify(ctx, "Confirm "+req.Procedure, false); err != nil {
			return nil, err
		}
		l.mu.Lock()
		l.stepUps[req.Procedure] = l.clock().Add(a.lifetimes().StepUp)
		l.mu.Unlock()
		return nil, nil
	})
	a.Rule("sys:auth:lockState", kernel.Rule{Effect: kernel.EffectReadonly})
	a.Rule("sys:auth:stepUp", kernel.Rule{Agent: kernel.AgentDeny})
	a.Rule("sys:auth:unlock", kernel.Rule{Agent: kernel.AgentDeny})
	return nil
}

func (a *App) refuseUnopenableLock() error {
	if a.cfg.Security.Lock == nil || a.opts.Verify != nil || nativecall.Installed() {
		return nil
	}
	return errors.New("app: security.lock is set but nothing on this platform can unlock it, so the window would stay locked; set app.Options.Verify, or leave security.lock out of this build")
}

func (a *App) verify(ctx context.Context, reason string, allowPIN bool) error {
	if a.opts.Verify != nil {
		return a.opts.Verify(ctx, reason, allowPIN)
	}
	_, err := hostapi.Biometric.Authenticate(ctx, &hostapi.AuthenticateRequest{Title: reason, AllowDeviceCredential: allowPIN})
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "this device cannot confirm who is there; set app.Options.Verify")
	}
	if ne, ok := errors.AsType[*native.Error](err); ok {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}

func (a *App) lockNow() {
	l := a.lock
	if l == nil || a.cfg.Security.Lock == nil {
		return
	}
	l.mu.Lock()
	was := l.locked
	l.locked = true
	l.mu.Unlock()
	if !was {
		a.Emit("sys:auth:locked", nil)
	}
}

func (a *App) isLocked() bool {
	l := a.lock
	if l == nil {
		return false
	}
	l.mu.Lock()
	idled := !l.locked && l.idle > 0 && l.clock().Sub(l.last) >= l.idle
	if idled {
		l.locked = true
	}
	locked := l.locked
	l.mu.Unlock()
	if idled {
		a.Emit("sys:auth:locked", nil)
	}
	return locked
}

func (a *App) watchIdle() {
	l := a.lock
	if a.isLocked() {
		return
	}
	l.mu.Lock()
	left := l.idle - l.clock().Sub(l.last)
	l.mu.Unlock()
	l.idleTimer.Reset(max(left, time.Second))
}

func (a *App) admitLocal(ctx context.Context, name string) (context.Context, error) {
	l := a.lock
	if l == nil {
		return ctx, nil
	}
	via := kernel.ViaFrom(ctx)
	if via == kernel.ViaWebSocket || via == kernel.ViaCLI {
		return ctx, nil
	}
	if !openWhileLocked[name] {
		if a.isLocked() {
			return ctx, fault.New(CodeLocked, "the app is locked; unlock it first")
		}
		if via == kernel.ViaIPC {
			l.mu.Lock()
			l.last = l.clock()
			l.mu.Unlock()
		}
	}
	if via != kernel.ViaIPC {
		return ctx, nil
	}
	l.mu.Lock()
	until, ok := l.stepUps[name]
	l.mu.Unlock()
	if ok && l.clock().Before(until) {
		info, _ := kernel.AuthInfoFrom(ctx)
		info.Acr = AcrLocalBio
		if !slices.Contains(info.Amr, AmrUserPresence) {
			info.Amr = append(append([]string(nil), info.Amr...), AmrUserPresence)
		}
		ctx = kernel.WithAuthInfo(ctx, info)
	}
	return ctx, nil
}
