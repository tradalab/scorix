// Package recorder records the microphone to AAC on Android, one recording at a time; the app needs
// the RECORD_AUDIO permission, which turning the module on adds. Elsewhere every call reports
// unavailable, so a page falls back to MediaRecorder in the browser.
package recorder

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

const maxMs = 600_000

type Module struct{}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "recorder" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "recorder" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[recorder] loading (v%s)", m.Version()))
	module.Expose(m, "Start", ctx.IPC, module.AtDevice())
	module.Expose(m, "Stop", ctx.IPC, module.AtDevice())
	module.Expose(m, "Cancel", ctx.IPC, module.AtDevice())
	module.Expose(m, "Status", ctx.IPC, module.AtDevice())
	return nil
}

type StartRequest struct {
	MaxMs int `json:"max_ms,omitempty"`
}

type Status struct {
	Recording bool    `json:"recording"`
	ElapsedMs int64   `json:"elapsed_ms"`
	Level     float64 `json:"level"`
}

type Recording struct {
	Data       []byte `json:"data"`
	Mime       string `json:"mime"`
	DurationMs int64  `json:"duration_ms"`
}

// Start records until Stop, max_ms (1-600000, default 600000) or the app leaving the screen; rejects busy and denied.
// JS: scorix.invoke("mod:recorder:Start", { max_ms: 120000 })
func (m *Module) Start(ctx context.Context, r StartRequest) (Status, error) {
	if r.MaxMs < 0 || r.MaxMs > maxMs {
		return Status{}, fault.New("invalid_request", fmt.Sprintf("max_ms %d must be between 0 and %d", r.MaxMs, maxMs))
	}
	out, err := hostapi.Recorder.Start(ctx, &hostapi.RecorderStart{MaxMs: int32(r.MaxMs)})
	if err != nil {
		return Status{}, mapErr(err)
	}
	return status(out), nil
}

// Stop ends the recording and hands over the m4a file (base64 to JS); not_found when nothing was recorded.
// JS: const { data, mime, duration_ms } = await scorix.invoke("mod:recorder:Stop")
func (m *Module) Stop(ctx context.Context) (Recording, error) {
	out, err := hostapi.Recorder.Stop(ctx, &hostapi.Empty{})
	if err != nil {
		return Recording{}, mapErr(err)
	}
	return Recording{Data: out.Data, Mime: out.Mime, DurationMs: out.DurationMs}, nil
}

// Cancel drops the recording; nothing recording is not an error.
// JS: scorix.invoke("mod:recorder:Cancel")
func (m *Module) Cancel(ctx context.Context) error {
	_, err := hostapi.Recorder.Cancel(ctx, &hostapi.Empty{})
	return mapErr(err)
}

// Status reports the running time and the peak loudness (0-1) since the previous Status, for a level meter.
// JS: scorix.invoke("mod:recorder:Status")
func (m *Module) Status(ctx context.Context) (Status, error) {
	out, err := hostapi.Recorder.Status(ctx, &hostapi.Empty{})
	if err != nil {
		return Status{}, mapErr(err)
	}
	return status(out), nil
}

func status(s *hostapi.RecorderStatus) Status {
	return Status{Recording: s.Recording, ElapsedMs: s.ElapsedMs, Level: s.Level}
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "native recording is available only on Android; use MediaRecorder elsewhere")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
