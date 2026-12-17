// Package appupdate runs Play's in-app update on Android; elsewhere, and for an app not installed
// from Play, every call reports unavailable.
package appupdate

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

func (m *Module) Name() string       { return "appupdate" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "appupdate" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[appupdate] loading (v%s)", m.Version()))
	module.Expose(m, "Check", ctx.IPC, module.AtDevice())
	module.Expose(m, "Start", ctx.IPC, module.AtDevice())
	module.Expose(m, "Complete", ctx.IPC, module.AtDevice())
	return nil
}

// Info is what Play knows of a newer version: Availability is available, none, in_progress or
// unknown; StalenessDays is -1 when unknown; InstallStatus is downloaded once a flexible one is in.
type Info struct {
	Availability  string `json:"availability"`
	VersionCode   int64  `json:"version_code"`
	StalenessDays int    `json:"staleness_days"`
	Priority      int    `json:"priority"`
	Flexible      bool   `json:"flexible"`
	Immediate     bool   `json:"immediate"`
	InstallStatus string `json:"install_status"`
}

type StartRequest struct {
	Mode string `json:"mode"`
}

type StartResult struct {
	Accepted bool `json:"accepted"`
}

// Downloaded is the payload of mod:appupdate:downloaded, sent by the host when a flexible update
// finishes downloading; Complete then installs it.
type Downloaded struct {
	Bytes int64 `json:"bytes"`
}

// Check asks Play whether a newer version is out.
// JS: scorix.invoke("mod:appupdate:Check")
func (m *Module) Check(ctx context.Context) (*Info, error) {
	i, err := hostapi.AppUpdate.Check(ctx, &hostapi.Empty{})
	if err != nil {
		return nil, mapErr(err)
	}
	return &Info{
		Availability: i.Availability, VersionCode: i.VersionCode, StalenessDays: int(i.StalenessDays),
		Priority: int(i.Priority), Flexible: i.Flexible, Immediate: i.Immediate, InstallStatus: i.InstallStatus,
	}, nil
}

// Start opens Play's flexible or immediate update flow; Accepted is false when the user declined.
// JS: scorix.invoke("mod:appupdate:Start", { mode: "flexible" })
func (m *Module) Start(ctx context.Context, req StartRequest) (*StartResult, error) {
	if req.Mode != "flexible" && req.Mode != "immediate" {
		return nil, fault.New("invalid_request", fmt.Sprintf("mode %q must be flexible or immediate", req.Mode))
	}
	r, err := hostapi.AppUpdate.Start(ctx, &hostapi.AppUpdateStart{Mode: req.Mode})
	if err != nil {
		return nil, mapErr(err)
	}
	return &StartResult{Accepted: r.Accepted}, nil
}

// Complete installs a downloaded flexible update and restarts the app.
// JS: scorix.invoke("mod:appupdate:Complete")
func (m *Module) Complete(ctx context.Context) error {
	_, err := hostapi.AppUpdate.Complete(ctx, &hostapi.Empty{})
	return mapErr(err)
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "in-app update is available only on Android, for an app installed from Play")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
