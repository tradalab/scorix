// Package foreground keeps an Android app running with the screen off, under an ongoing
// notification, and posts alarm notifications that sound on a locked phone. Desktop, web and iOS
// report unavailable.
package foreground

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

type Config struct {
	Enabled bool `json:"enabled"`
}

type Module struct {
	cfg Config
}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "foreground" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "foreground" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[foreground] loading (v%s)", m.Version()))
	if err := ctx.Decode(&m.cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	module.Expose(m, "Start", ctx.IPC, module.AtDevice())
	module.Expose(m, "Update", ctx.IPC, module.AtDevice())
	module.Expose(m, "Stop", ctx.IPC, module.AtDevice())
	module.Expose(m, "Running", ctx.IPC, module.AtDevice())
	module.Expose(m, "Alert", ctx.IPC, module.AtDevice())
	module.Expose(m, "ClearAlert", ctx.IPC, module.AtDevice())
	return nil
}

// StartRequest is the ongoing notification; a tap on it opens the app.
type StartRequest struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

// AlertRequest is one alarm. Alerting an ID still showing changes nothing, since a quiet update
// would stop its sound; ClearAlert first to change the words.
type AlertRequest struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// Fault codes: invalid_request, denied (notifications refused or off), background (the app is not
// on screen), failed, unavailable. Starting again while running only replaces the text.
func (m *Module) Start(ctx context.Context, req StartRequest) error { return Start(ctx, req) }

// Fault codes: not_running, unavailable.
func (m *Module) Update(ctx context.Context, text string) error { return Update(ctx, text) }

func (m *Module) Stop(ctx context.Context) error { return Stop(ctx) }

func (m *Module) Running(ctx context.Context) (bool, error) { return Running(ctx) }

// Fault codes: invalid_request, denied (notifications or the alarm channel off), unavailable.
func (m *Module) Alert(ctx context.Context, req AlertRequest) error { return Alert(ctx, req) }

func (m *Module) ClearAlert(ctx context.Context, id string) error { return ClearAlert(ctx, id) }

// Start runs the foreground service, which holds a partial wake lock, a Wi-Fi lock and a multicast
// lock until Stop. Call it while the app is on screen. Fault codes: invalid_request, denied,
// background, failed, unavailable.
func Start(ctx context.Context, req StartRequest) error {
	if req.Title == "" && req.Text == "" {
		return fault.New("invalid_request", "the ongoing notification needs a title or a text")
	}
	_, err := hostapi.Foreground.Start(ctx, &hostapi.ForegroundNotice{Title: req.Title, Text: req.Text})
	return mapErr(err)
}

// Update replaces the text of the ongoing notification. Fault codes: not_running, unavailable.
func Update(ctx context.Context, text string) error {
	_, err := hostapi.Foreground.Update(ctx, &hostapi.ForegroundNotice{Text: text})
	return mapErr(err)
}

// Stop ends the service and releases its locks; stopping a service not running is no error.
func Stop(ctx context.Context) error {
	_, err := hostapi.Foreground.Stop(ctx, &hostapi.Empty{})
	return mapErr(err)
}

func Running(ctx context.Context) (bool, error) {
	s, err := hostapi.Foreground.Running(ctx, &hostapi.Empty{})
	if err != nil {
		return false, mapErr(err)
	}
	return s.Running, nil
}

// Alert posts an urgent alarm with alarm audio and vibration that repeats until the user opens it
// or ClearAlert; it works without Start. Fault codes: invalid_request, denied, unavailable.
func Alert(ctx context.Context, req AlertRequest) error {
	if req.ID == "" {
		return fault.New("invalid_request", "an alert needs an id, which ClearAlert takes")
	}
	if req.Title == "" && req.Text == "" {
		return fault.New("invalid_request", "an alert needs a title or a text")
	}
	_, err := hostapi.Foreground.Alert(ctx, &hostapi.ForegroundAlert{Key: req.ID, Title: req.Title, Text: req.Text})
	return mapErr(err)
}

// ClearAlert takes the alert down; an unknown id is no error.
func ClearAlert(ctx context.Context, id string) error {
	if id == "" {
		return fault.New("invalid_request", "nothing to clear: id is empty")
	}
	_, err := hostapi.Foreground.ClearAlert(ctx, &hostapi.ForegroundAlertKey{Key: id})
	return mapErr(err)
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "a foreground service runs only on Android")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		if ne.Code == "no_plugin" {
			return fault.New(fault.CodeUnavailable, "this app has no foreground plugin: only an Android build with the foreground module on carries one")
		}
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
