// Package review asks for a Play Store rating from inside the app on Android; desktop reports unavailable.
package review

import (
	"context"
	"errors"
	"fmt"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/native"
)

type Module struct{}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "review" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "review" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[review] loading (v%s)", m.Version()))
	module.Expose(m, "Request", ctx.IPC, module.AtDevice())
	return nil
}

type Outcome struct {
	Shown string `json:"shown"`
}

// Request shows Play's review sheet, or the store listing when the app is not from Play or the sheet
// cannot appear. "flow" means the sheet ran, not that the user rated: Play decides whether it shows.
// JS: scorix.invoke("mod:review:Request")
func (m *Module) Request(ctx context.Context) (*Outcome, error) {
	o, err := hostapi.Review.Request(ctx, &hostapi.Empty{})
	if err != nil {
		return nil, mapErr(err)
	}
	return &Outcome{Shown: o.Shown}, nil
}

func mapErr(err error) error {
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "an in-app review is available only on Android")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
