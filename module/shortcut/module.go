// Package shortcut manages the launcher shortcuts an Android app adds while running, from Android 7.1;
// the static ones come from android.shortcuts in scorix.yaml. Elsewhere every call reports unavailable.
package shortcut

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/native"
)

type Module struct{}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "shortcut" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "shortcut" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[shortcut] loading (v%s)", m.Version()))
	module.Expose(m, "Set", ctx.IPC, module.AtDevice())
	module.Expose(m, "List", ctx.IPC, module.AtDevice())
	module.Expose(m, "Remove", ctx.IPC, module.AtDevice())
	module.Expose(m, "Launch", ctx.IPC, module.AtDevice())
	return nil
}

// Shortcut is one launcher entry. Icon names a drawable bundled in the app, empty for the app icon;
// Route is what the page receives when the shortcut is tapped.
type Shortcut struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Icon  string `json:"icon,omitempty"`
	Route string `json:"route"`
}

type List struct {
	Items []Shortcut `json:"items"`
}

type IDs struct {
	IDs []string `json:"ids"`
}

// Launch is the payload of mod:shortcut:opened and what Launch returns: the shortcut the app was
// opened from, static or dynamic. Both fields are empty when none was.
type Launch struct {
	ID    string `json:"id"`
	Route string `json:"route"`
}

var drawableRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// Set adds the shortcuts, replacing any of the same id; it rejects invalid_request past the launcher's limit.
// JS: scorix.invoke("mod:shortcut:Set", { items: [{ id: "draw", label: "Draw", route: "/draw" }] })
func (m *Module) Set(ctx context.Context, l List) error {
	items := make([]hostapi.ShortcutItem, 0, len(l.Items))
	for _, s := range l.Items {
		if s.ID == "" || s.Label == "" {
			return fault.New("invalid_request", "a shortcut needs an id and a label")
		}
		if s.Icon != "" && !drawableRe.MatchString(s.Icon) {
			return fault.New("invalid_request", fmt.Sprintf("shortcut %s icon %q must be a drawable name such as ic_draw", s.ID, s.Icon))
		}
		items = append(items, hostapi.ShortcutItem{Id: s.ID, Label: s.Label, Icon: s.Icon, Route: s.Route})
	}
	_, err := hostapi.Shortcut.Set(ctx, &hostapi.ShortcutList{Items: items})
	return mapErr(err)
}

// List returns the shortcuts Set added, not the static ones.
// JS: scorix.invoke("mod:shortcut:List")
func (m *Module) List(ctx context.Context) (*List, error) {
	l, err := hostapi.Shortcut.List(ctx, &hostapi.Empty{})
	if err != nil {
		return nil, mapErr(err)
	}
	out := &List{Items: []Shortcut{}}
	for _, s := range l.Items {
		out.Items = append(out.Items, Shortcut{ID: s.Id, Label: s.Label, Icon: s.Icon, Route: s.Route})
	}
	return out, nil
}

// Remove drops the shortcuts Set added under these ids; an unknown id is skipped.
// JS: scorix.invoke("mod:shortcut:Remove", { ids: ["draw"] })
func (m *Module) Remove(ctx context.Context, ids IDs) error {
	_, err := hostapi.Shortcut.Remove(ctx, &hostapi.ShortcutIds{Ids: ids.IDs})
	return mapErr(err)
}

// Launch is the shortcut the app was last opened from, for a page that loaded after mod:shortcut:opened.
// JS: scorix.invoke("mod:shortcut:Launch")
func (m *Module) Launch(ctx context.Context) (*Launch, error) {
	s, err := hostapi.Shortcut.Launch(ctx, &hostapi.Empty{})
	if err != nil {
		return nil, mapErr(err)
	}
	return &Launch{ID: s.Id, Route: s.Route}, nil
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "app shortcuts are available only on Android")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
