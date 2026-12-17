package redact

import (
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/internal/redactpb"
)

func secretive(t testing.TB) *redactpb.Account {
	t.Helper()
	inner, err := anypb.New(&redactpb.Owner{Team: "core", Token: "in-any"})
	if err != nil {
		t.Fatal(err)
	}
	pin := "1234"
	return &redactpb.Account{
		Id: "a1", Name: "ops", Password: "hunter2", PrivateKey: []byte{1, 2}, Pin: &pin,
		Owner:   &redactpb.Owner{Team: "core", Token: "owner-token"},
		Members: []*redactpb.Owner{{Team: "edge", Token: "member-token"}},
		ByTeam:  map[string]*redactpb.Owner{"core": {Team: "core", Token: "map-token"}},
		Extra:   inner,
	}
}

func leaked(m protoreflect.Message) []string {
	var out []string
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if WriteOnly(fd) {
			out = append(out, string(fd.FullName()))
			return true
		}
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
					out = append(out, leaked(e.Message())...)
					return true
				})
			}
		case fd.Kind() != protoreflect.MessageKind:
		case fd.IsList():
			for i := 0; i < v.List().Len(); i++ {
				out = append(out, leaked(v.List().Get(i).Message())...)
			}
		case fd.Message().FullName() == anyName:
			if inner, err := v.Message().Interface().(*anypb.Any).UnmarshalNew(); err == nil {
				out = append(out, leaked(inner.ProtoReflect())...)
			}
		default:
			out = append(out, leaked(v.Message())...)
		}
		return true
	})
	return out
}

func TestAWriteOnlyFieldIsClearedThroughMessagesListsMapsAndAny(t *testing.T) {
	in := secretive(t)
	got := Response(in).(*redactpb.Account)
	if l := leaked(got.ProtoReflect()); len(l) > 0 {
		t.Fatalf("write_only fields left in the response: %v", l)
	}
	if got.Id != "a1" || got.Name != "ops" || got.Owner.Team != "core" || got.Members[0].Team != "edge" || got.ByTeam["core"].Team != "core" {
		t.Fatalf("Response took more than the write_only fields: %v", got)
	}
	if !proto.Equal(in, secretive(t)) {
		t.Fatal("Response changed the message it was given")
	}
}

func TestAMessageThatCannotHoldAWriteOnlyFieldIsReturnedAsIs(t *testing.T) {
	in := wrapperspb.String("x")
	if Response(in) != proto.Message(in) {
		t.Fatal("Response copied a message whose type has no write_only field")
	}
	if Response(nil) != nil {
		t.Fatal("a nil message came back non-nil")
	}
}

func TestSetFieldsNamesTheWriteOnlyFieldsThatHoldAValue(t *testing.T) {
	got := SetFields(secretive(t))
	if want := []string{"password", "pin", "privateKey"}; !slices.Equal(got, want) {
		t.Fatalf("SetFields = %v, want %v", got, want)
	}
	if got := SetFields(&redactpb.Account{Name: "ops"}); len(got) != 0 {
		t.Fatalf("SetFields of a message with no secret = %v", got)
	}
}

func TestAnEmptyWriteOnlyFieldKeepsTheStoredValue(t *testing.T) {
	stored := secretive(t)
	incoming := &redactpb.Account{Id: "a1", Name: "renamed", PrivateKey: []byte{9}, Owner: &redactpb.Owner{Team: "core"}}
	Keep(stored, incoming)
	if incoming.Password != "hunter2" || incoming.GetPin() != "1234" || incoming.Owner.Token != "owner-token" {
		t.Fatalf("an empty write_only field did not take the stored value: %v", incoming)
	}
	if incoming.Name != "renamed" || !slices.Equal(incoming.PrivateKey, []byte{9}) {
		t.Fatalf("Keep overwrote a field the caller sent: %v", incoming)
	}
	stored.Owner.Token = "changed"
	if incoming.Owner.Token != "owner-token" {
		t.Fatal("Keep shared the stored nested message instead of copying its value")
	}
	Keep(stored, &redactpb.Owner{})
	Keep(nil, incoming)

	model := ""
	KeepString(&model, "stored")
	sent := "new"
	KeepString(&sent, "stored")
	KeepString(nil, "stored")
	if model != "stored" || sent != "new" {
		t.Fatalf("KeepString: empty %q, sent %q", model, sent)
	}
}

func FuzzResponseNeverLeavesAWriteOnlyValue(f *testing.F) {
	seed, err := proto.Marshal(secretive(f))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, wire []byte) {
		var in redactpb.Account
		if proto.Unmarshal(wire, &in) != nil {
			t.Skip()
		}
		before := proto.Clone(&in)
		got := Response(&in).(*redactpb.Account)
		if l := leaked(got.ProtoReflect()); len(l) > 0 {
			t.Fatalf("write_only fields left in the response: %v", l)
		}
		if !proto.Equal(&in, before) {
			t.Fatal("Response changed the message it was given")
		}
		if got.Id != in.Id || got.Name != in.Name || len(got.Members) != len(in.Members) || len(got.ByTeam) != len(in.ByTeam) {
			t.Fatalf("Response took more than the write_only fields: %v from %v", got, &in)
		}
	})
}

func TestALogOfARequestCarriesNoWriteOnlyFieldAtAnyDepth(t *testing.T) {
	msg := secretive(t)
	if got := leaked(Log(msg).ProtoReflect()); len(got) != 0 {
		t.Fatalf("an audit record would carry %v", got)
	}
	if msg.Password != "hunter2" {
		t.Fatal("the request itself was changed")
	}
}
