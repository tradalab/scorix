package speech

import (
	"context"
	"strings"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestEveryValidCallIsUnavailableOffAndroid(t *testing.T) {
	m, ctx := New(), context.Background()
	_, avail := m.Available(ctx, Lang{Lang: "vi"})
	for name, err := range map[string]error{
		"speak":     m.Speak(ctx, Text{Text: "Ban đầu có Ngôi Lời", Lang: "vi"}),
		"stop":      m.Stop(ctx),
		"available": avail,
	} {
		if fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%s err = %v, want unavailable", name, err)
		}
	}
}

func TestABadTextIsRefusedBeforeTheHost(t *testing.T) {
	m, ctx := New(), context.Background()
	for name, txt := range map[string]Text{
		"blank text":         {Text: "  \n"},
		"text over limit":    {Text: strings.Repeat("a", maxTextRunes+1)},
		"rate above two":     {Text: "a", Rate: new(2.5)},
		"pitch below a half": {Text: "a", Pitch: new(0.1)},
	} {
		if err := m.Speak(ctx, txt); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%s err = %v, want invalid_request", name, err)
		}
	}
}

func TestRateAndPitchDefaultToNormal(t *testing.T) {
	if v, err := scale("rate", nil); v != 1 || err != nil {
		t.Errorf("nil rate = %v, %v; want 1", v, err)
	}
}
