package app

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/idl/scorixpb"
	"github.com/tradalab/scorix/internal/redactpb"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/validate"
)

type ruledLink struct {
	Url       string                 `json:"url"`
	Slug      string                 `json:"slug"`
	MaxClicks int32                  `json:"max_clicks"`
	Tags      []string               `json:"tags"`
	Rank      *int64                 `json:"rank"`
	Kind      string                 `json:"kind"`
	Target    ruledTarget            `json:"target"`
	More      []ruledTarget          `json:"more"`
	ByName    map[string]ruledTarget `json:"by_name"`
	Blob      []byte                 `json:"blob"`
	Color     string                 `json:"color"`
}

func (ruledLink) FieldRules() map[string]validate.Rules {
	return map[string]validate.Rules{
		"url":        {Required: true, MaxLen: 40, Format: scorixpb.Format_HTTP_URL},
		"slug":       {MinLen: 3, MaxLen: 8, Pattern: "^[a-z0-9-]+$"},
		"max_clicks": {Min: validate.Bound(0), Max: validate.Bound(100)},
		"tags":       {MaxItems: 2, MinLen: 2},
		"rank":       {Required: true, Min: validate.Bound(1)},
		"kind":       {OneOf: []string{"public", "private"}},
		"blob":       {MaxLen: 4},
		"color":      {Required: true},
	}
}

type ruledTarget struct {
	Id   string       `json:"id"`
	Next *ruledTarget `json:"next"`
}

func (ruledTarget) FieldRules() map[string]validate.Rules {
	return map[string]validate.Rules{"id": {Required: true, Format: scorixpb.Format_UUID}}
}

func TestTheDesktopBridgeRefusesTheRulesEveryTransportRefuses(t *testing.T) {
	raw, err := os.ReadFile("../validate/testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name string
		In   json.RawMessage
		Want []string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	a := newTestApp(t)
	ran := 0
	a.RequestType("links:save", (*ruledLink)(nil))
	a.Command("links:save", func(context.Context, json.RawMessage, ChunkStream) (any, error) { ran++; return nil, nil })
	RegisterServerStream(a, "links:watch", func(_ context.Context, _ *ruledLink, _ Sink[ruledLink]) error { ran++; return nil })
	ctx := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			before := ran
			_, err := a.reg.Invoke(ctx, "links:save", c.In)
			got := []string{}
			for _, v := range validate.Violations(err) {
				got = append(got, v.Field+" "+v.Rule)
			}
			if !slices.Equal(got, c.Want) || (ran > before) != (len(c.Want) == 0) {
				t.Errorf("refused %v (%v), want %v; the handler ran = %v", got, err, c.Want, ran > before)
			}
			if len(c.Want) > 0 && fault.CodeOf(err) != fault.CodeInvalid {
				t.Errorf("code = %q", fault.CodeOf(err))
			}
			before = ran
			if err := a.gate(ctx, "links:watch", c.In, func(context.Context) error { ran++; return nil }); (err == nil) != (len(c.Want) == 0) || (ran > before) != (err == nil) {
				t.Errorf("server stream: %v", err)
			}
		})
	}
}

func TestARequestTypeThatIsAProtoMessageKeepsItsRules(t *testing.T) {
	a := newTestApp(t)
	ran := 0
	a.RequestType("team:invite", (*redactpb.Invite)(nil))
	a.Command("team:invite", func(context.Context, json.RawMessage, ChunkStream) (any, error) { ran++; return nil, nil })
	ctx := caller(context.Background(), kernel.ViaIPC, LocalPrincipal())
	for in, want := range map[string]string{
		`{"email":"x","seat_count":10}`: "email format seatCount max",
		`null`:                          "email required seatCount min",
		`{"email":"a@b.vn","seatCount":1,"later":1}`: "",
	} {
		before := ran
		_, err := a.reg.Invoke(ctx, "team:invite", json.RawMessage(in))
		var got []string
		for _, v := range validate.Violations(err) {
			got = append(got, v.Field, v.Rule)
		}
		if strings.Join(got, " ") != want || (ran > before) != (want == "") {
			t.Errorf("%s refused %v (%v), want %q; the handler ran = %v", in, got, err, want, ran > before)
		}
	}
}
