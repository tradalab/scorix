package audio

import (
	"context"
	"math"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestEveryValidCallIsUnavailableOffAndroid(t *testing.T) {
	m, ctx := New(), context.Background()
	_, play := m.Play(ctx, PlayRequest{ID: "harvest"})
	for name, err := range map[string]error{
		"load":         m.Load(ctx, Clip{ID: "harvest", Data: []byte{1}}),
		"unload":       m.Unload(ctx, ID{ID: "harvest"}),
		"play":         play,
		"stop":         m.Stop(ctx, Stream{Stream: 1}),
		"music play":   m.MusicPlay(ctx, MusicRequest{ID: "theme"}),
		"music pause":  m.MusicPause(ctx),
		"music resume": m.MusicResume(ctx),
		"music stop":   m.MusicStop(ctx),
		"music volume": m.MusicVolume(ctx, Volume{Volume: new(0.5)}),
	} {
		if fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s err = %v, want unavailable", name, err)
		}
	}
}

func TestABadRequestIsRefusedBeforeTheHost(t *testing.T) {
	m, ctx := New(), context.Background()
	_, loud := m.Play(ctx, PlayRequest{ID: "a", Volume: new(1.5)})
	_, fast := m.Play(ctx, PlayRequest{ID: "a", Rate: new(3.0)})
	_, slow := m.Play(ctx, PlayRequest{ID: "a", Rate: new(0.1)})
	_, loop := m.Play(ctx, PlayRequest{ID: "a", Loop: -2})
	_, huge := m.Play(ctx, PlayRequest{ID: "a", Loop: math.MaxInt32 + 1})
	_, noID := m.Play(ctx, PlayRequest{})
	for name, err := range map[string]error{
		"clip without id":        m.Load(ctx, Clip{Data: []byte{1}}),
		"clip without data":      m.Load(ctx, Clip{ID: "a"}),
		"clip over the limit":    m.Load(ctx, Clip{ID: "a", Data: make([]byte, maxClipBytes+1)}),
		"volume above one":       loud,
		"rate above two":         fast,
		"rate below a half":      slow,
		"loop below minus one":   loop,
		"negative music volume":  m.MusicPlay(ctx, MusicRequest{ID: "t", Volume: new(-0.1)}),
		"music volume above one": m.MusicVolume(ctx, Volume{Volume: new(2.0)}),
		"music volume missing":   m.MusicVolume(ctx, Volume{}),
		"loop past int32":        huge,
		"play without id":        noID,
		"unload without id":      m.Unload(ctx, ID{}),
		"music without id":       m.MusicPlay(ctx, MusicRequest{}),
	} {
		if fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%s err = %v, want invalid_request", name, err)
		}
	}
}

func TestVolumeDefaultsToFullAndMustStayWithinZeroToOne(t *testing.T) {
	if v, err := unit("volume", nil, 1); v != 1 || err != nil {
		t.Errorf("nil volume = %v, %v; want 1", v, err)
	}
	if v, err := unit("volume", new(0.0), 1); v != 0 || err != nil {
		t.Errorf("zero volume = %v, %v; want 0, a silent play the caller asked for", v, err)
	}
}
