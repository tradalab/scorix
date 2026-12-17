// Package haptics plays touch feedback on Android without the VIBRATE permission; it does nothing
// when the user turned touch feedback off, and reports unavailable elsewhere.
package haptics

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/native"
)

type Module struct{}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "haptics" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "haptics" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[haptics] loading (v%s)", m.Version()))
	module.Expose(m, "Impact", ctx.IPC, module.AtDevice())
	module.Expose(m, "Notification", ctx.IPC, module.AtDevice())
	module.Expose(m, "Selection", ctx.IPC, module.AtDevice())
	return nil
}

type Style struct {
	Style string `json:"style"`
}

var styles = map[string][]string{
	"impact":       {"", "light", "medium", "heavy", "rigid", "soft"},
	"notification": {"", "success", "warning", "error"},
}

// Impact is a tap of weight light, medium (the default), heavy, rigid or soft.
// JS: scorix.invoke("mod:haptics:Impact", { style: "light" })
func (m *Module) Impact(ctx context.Context, s Style) error { return perform(ctx, "impact", s.Style) }

// Notification marks an outcome: success (the default), warning or error.
// JS: scorix.invoke("mod:haptics:Notification", { style: "error" })
func (m *Module) Notification(ctx context.Context, s Style) error {
	return perform(ctx, "notification", s.Style)
}

// Selection is the light tick of a value changing under the finger.
// JS: scorix.invoke("mod:haptics:Selection")
func (m *Module) Selection(ctx context.Context) error { return perform(ctx, "selection", "") }

func perform(ctx context.Context, kind, style string) error {
	if ok, known := styles[kind]; known && !slices.Contains(ok, style) {
		return fault.New("invalid_request", fmt.Sprintf("%s style %q must be one of %v", kind, style, ok[1:]))
	}
	_, err := hostapi.Haptics.Perform(ctx, &hostapi.HapticStyle{Kind: kind, Style: style})
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "haptics are available only on Android")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
