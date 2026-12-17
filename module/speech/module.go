// Package speech reads text aloud through Android's text-to-speech engine, one text at a time.
// Elsewhere every call reports unavailable, so a page falls back to speechSynthesis.
package speech

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/native"
)

const (
	maxTextRunes = 100_000
	minScale     = 0.5
	maxScale     = 2.0
)

type Module struct{}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "speech" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "speech" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[speech] loading (v%s)", m.Version()))
	module.Expose(m, "Speak", ctx.IPC, module.AtDevice())
	module.Expose(m, "Stop", ctx.IPC, module.AtDevice())
	module.Expose(m, "Available", ctx.IPC, module.AtDevice())
	return nil
}

type Text struct {
	Text  string   `json:"text"`
	Lang  string   `json:"lang,omitempty"`
	Rate  *float64 `json:"rate,omitempty"`
	Pitch *float64 `json:"pitch,omitempty"`
}

type Lang struct {
	Lang string `json:"lang,omitempty"`
}

type Support struct {
	Available bool `json:"available"`
	NeedsData bool `json:"needs_data"`
}

// Speak resolves once the text is read; canceled when Stop or a later Speak cuts in, unsupported without a voice for lang.
// JS: await scorix.invoke("mod:speech:Speak", { text, lang: "vi", rate: 0.9 })
func (m *Module) Speak(ctx context.Context, t Text) error {
	if strings.TrimSpace(t.Text) == "" {
		return fault.New("invalid_request", "text is empty")
	}
	if n := len([]rune(t.Text)); n > maxTextRunes {
		return fault.New("invalid_request", fmt.Sprintf("text is %d characters, the limit is %d", n, maxTextRunes))
	}
	rate, err := scale("rate", t.Rate)
	if err != nil {
		return err
	}
	pitch, err := scale("pitch", t.Pitch)
	if err != nil {
		return err
	}
	_, err = hostapi.Speech.Speak(ctx, &hostapi.SpeechText{Text: t.Text, Lang: t.Lang, Rate: rate, Pitch: pitch})
	return mapErr(err)
}

// Stop cuts the text being read; nothing being read is not an error.
// JS: scorix.invoke("mod:speech:Stop")
func (m *Module) Stop(ctx context.Context) error {
	_, err := hostapi.Speech.Stop(ctx, &hostapi.Empty{})
	return mapErr(err)
}

// Available says whether a voice reads lang (empty is the device language); needs_data when it is not downloaded yet.
// JS: const { available } = await scorix.invoke("mod:speech:Available", { lang: "vi" })
func (m *Module) Available(ctx context.Context, l Lang) (Support, error) {
	out, err := hostapi.Speech.Available(ctx, &hostapi.SpeechLang{Lang: l.Lang})
	if err != nil {
		return Support{}, mapErr(err)
	}
	return Support{Available: out.Available, NeedsData: out.NeedsData}, nil
}

func scale(name string, v *float64) (float64, error) {
	if v == nil {
		return 1, nil
	}
	if *v < minScale || *v > maxScale {
		return 0, fault.New("invalid_request", fmt.Sprintf("%s %v must be between %v and %v", name, *v, minScale, maxScale))
	}
	return *v, nil
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "native speech is available only on Android; use speechSynthesis elsewhere")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
