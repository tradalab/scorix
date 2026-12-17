// Package link hands the page the http and https links (android.deep_links) that opened the
// Android app. Links of an app.protocols scheme keep going through sys:open-url.
package link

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

func (m *Module) Name() string       { return "link" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "link" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[link] loading (v%s)", m.Version()))
	module.Expose(m, "Launch", ctx.IPC, module.AtDevice())
	return nil
}

// Opened is the payload of mod:link:opened, sent by the host for each link that opens the app,
// and what Launch returns; URL is empty when no link has.
type Opened struct {
	URL string `json:"url"`
}

// Launch is the link the app was last opened with, for a page that loaded after mod:link:opened.
// JS: scorix.invoke("mod:link:Launch")
func (m *Module) Launch(ctx context.Context) (*Opened, error) {
	u, err := hostapi.Link.Launch(ctx, &hostapi.Empty{})
	if err == nil {
		return &Opened{URL: u.Url}, nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return nil, fault.New(fault.CodeUnavailable, "app links are available only on Android")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return nil, fault.New(ne.Code, ne.Message)
	}
	return nil, err
}
