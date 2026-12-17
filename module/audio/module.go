// Package audio plays game sound on Android: low-latency effects mixed together and one music
// track, both held while the app is off screen (Play is refused then). Elsewhere every call
// reports unavailable, so a page falls back to Web Audio.
package audio

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/native"
)

const (
	maxClipBytes = 16 << 20
	minRate      = 0.5
	maxRate      = 2.0
)

type Module struct{}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "audio" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "audio" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[audio] loading (v%s)", m.Version()))
	module.Expose(m, "Load", ctx.IPC, module.AtDevice())
	module.Expose(m, "Unload", ctx.IPC, module.AtDevice())
	module.Expose(m, "Play", ctx.IPC, module.AtDevice())
	module.Expose(m, "Stop", ctx.IPC, module.AtDevice())
	module.Expose(m, "MusicPlay", ctx.IPC, module.AtDevice())
	module.Expose(m, "MusicPause", ctx.IPC, module.AtDevice())
	module.Expose(m, "MusicResume", ctx.IPC, module.AtDevice())
	module.Expose(m, "MusicStop", ctx.IPC, module.AtDevice())
	module.Expose(m, "MusicVolume", ctx.IPC, module.AtDevice())
	return nil
}

type Clip struct {
	ID    string `json:"id"`
	Data  []byte `json:"data"`
	Music bool   `json:"music,omitempty"`
}

type ID struct {
	ID string `json:"id"`
}

type PlayRequest struct {
	ID     string   `json:"id"`
	Volume *float64 `json:"volume,omitempty"`
	Rate   *float64 `json:"rate,omitempty"`
	Loop   int      `json:"loop,omitempty"`
}

type Stream struct {
	Stream int `json:"stream"`
}

type MusicRequest struct {
	ID     string   `json:"id"`
	Volume *float64 `json:"volume,omitempty"`
	Loop   *bool    `json:"loop,omitempty"`
}

type Volume struct {
	Volume *float64 `json:"volume"`
}

// Load keeps an encoded clip (ogg, mp3, wav, m4a; base64 from JS) under its id, replacing one of the same id.
// JS: scorix.invoke("mod:audio:Load", { id: "harvest", data: base64, music: false })
func (m *Module) Load(ctx context.Context, c Clip) error {
	if c.ID == "" {
		return fault.New("invalid_request", "a clip needs an id")
	}
	if len(c.Data) == 0 || len(c.Data) > maxClipBytes {
		return fault.New("invalid_request", fmt.Sprintf("clip %q is %d bytes, want 1 to %d", c.ID, len(c.Data), maxClipBytes))
	}
	_, err := hostapi.Audio.Load(ctx, &hostapi.AudioClip{Id: c.ID, Data: c.Data, Music: c.Music})
	return mapErr(err)
}

// Unload frees a clip and cancels a Load of it still in flight; an id never loaded is not an error.
// JS: scorix.invoke("mod:audio:Unload", { id: "harvest" })
func (m *Module) Unload(ctx context.Context, id ID) error {
	if err := needID(id.ID); err != nil {
		return err
	}
	_, err := hostapi.Audio.Unload(ctx, &hostapi.AudioId{Id: id.ID})
	return mapErr(err)
}

// Play starts an effect at volume 0-1 (default 1) and rate 0.5-2 (default 1); loop -1 repeats until Stop.
// JS: scorix.invoke("mod:audio:Play", { id: "harvest", volume: 0.8 })
func (m *Module) Play(ctx context.Context, r PlayRequest) (Stream, error) {
	if err := needID(r.ID); err != nil {
		return Stream{}, err
	}
	vol, err := unit("volume", r.Volume, 1)
	if err != nil {
		return Stream{}, err
	}
	rate := 1.0
	if r.Rate != nil {
		if *r.Rate < minRate || *r.Rate > maxRate {
			return Stream{}, fault.New("invalid_request", fmt.Sprintf("rate %v must be between %v and %v", *r.Rate, minRate, maxRate))
		}
		rate = *r.Rate
	}
	if r.Loop < -1 || r.Loop > math.MaxInt32 {
		return Stream{}, fault.New("invalid_request", fmt.Sprintf("loop %d must be between -1 and %d", r.Loop, math.MaxInt32))
	}
	out, err := hostapi.Audio.Play(ctx, &hostapi.AudioPlay{Id: r.ID, Volume: vol, Rate: rate, Loop: int32(r.Loop)})
	if err != nil {
		return Stream{}, mapErr(err)
	}
	return Stream{Stream: int(out.Stream)}, nil
}

// Stop ends one playing effect; a stream already finished is not an error.
// JS: scorix.invoke("mod:audio:Stop", { stream })
func (m *Module) Stop(ctx context.Context, s Stream) error {
	_, err := hostapi.Audio.Stop(ctx, &hostapi.AudioStream{Stream: int32(s.Stream)})
	return mapErr(err)
}

// MusicPlay replaces the current track; it loops unless loop is false, at volume 0-1 (default 1).
// JS: scorix.invoke("mod:audio:MusicPlay", { id: "garden-theme" })
func (m *Module) MusicPlay(ctx context.Context, r MusicRequest) error {
	if err := needID(r.ID); err != nil {
		return err
	}
	vol, err := unit("volume", r.Volume, 1)
	if err != nil {
		return err
	}
	loop := r.Loop == nil || *r.Loop
	_, err = hostapi.Audio.MusicPlay(ctx, &hostapi.AudioMusic{Id: r.ID, Volume: vol, Loop: loop})
	return mapErr(err)
}

// MusicPause holds the track until MusicResume, also across the app leaving and coming back.
// JS: scorix.invoke("mod:audio:MusicPause")
func (m *Module) MusicPause(ctx context.Context) error {
	_, err := hostapi.Audio.MusicPause(ctx, &hostapi.Empty{})
	return mapErr(err)
}

// MusicResume continues a paused track.
// JS: scorix.invoke("mod:audio:MusicResume")
func (m *Module) MusicResume(ctx context.Context) error {
	_, err := hostapi.Audio.MusicResume(ctx, &hostapi.Empty{})
	return mapErr(err)
}

// MusicStop ends the track; MusicResume after it does nothing.
// JS: scorix.invoke("mod:audio:MusicStop")
func (m *Module) MusicStop(ctx context.Context) error {
	_, err := hostapi.Audio.MusicStop(ctx, &hostapi.Empty{})
	return mapErr(err)
}

// MusicVolume sets the playing track's volume, 0-1, required; the next MusicPlay sets its own.
// JS: scorix.invoke("mod:audio:MusicVolume", { volume: 0.4 })
func (m *Module) MusicVolume(ctx context.Context, v Volume) error {
	if v.Volume == nil {
		return fault.New("invalid_request", "volume is required")
	}
	vol, err := unit("volume", v.Volume, 1)
	if err != nil {
		return err
	}
	_, err = hostapi.Audio.MusicVolume(ctx, &hostapi.AudioVolume{Volume: vol})
	return mapErr(err)
}

func needID(id string) error {
	if id == "" {
		return fault.New("invalid_request", "an id is required")
	}
	return nil
}

func unit(name string, v *float64, def float64) (float64, error) {
	if v == nil {
		return def, nil
	}
	if *v < 0 || *v > 1 {
		return 0, fault.New("invalid_request", fmt.Sprintf("%s %v must be between 0 and 1", name, *v))
	}
	return *v, nil
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "native audio is available only on Android; use Web Audio elsewhere")
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
