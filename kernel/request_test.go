package kernel

import (
	"context"
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/types/known/typepb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestProtoFieldsReadsTopLevelScalarsByProtoOrJSONName(t *testing.T) {
	f := ProtoFields(&typepb.Field{Name: "Get", Packed: true, TypeUrl: "u", Number: -7, Kind: typepb.Field_TYPE_STRING, Options: []*typepb.Option{{Name: "x"}}})
	cases := []struct {
		name, want string
		ok         bool
	}{
		{"name", "Get", true},
		{"packed", "true", true},
		{"typeUrl", "u", true},
		{"type_url", "u", true},
		{"number", "-7", true},
		{"kind", "TYPE_STRING", true},
		{"json_name", "", true},
		{"options", "", false},
		{"missing", "", false},
	}
	for _, c := range cases {
		got, ok := f.Field(c.name)
		if got != c.want || ok != c.ok {
			t.Errorf("Field(%q) = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
	if got, _ := ProtoFields(wrapperspb.Int64(-42)).Field("value"); got != "-42" {
		t.Errorf("an int64 reads %q, want base 10", got)
	}
	if got, _ := ProtoFields(wrapperspb.UInt64(18446744073709551615)).Field("value"); got != "18446744073709551615" {
		t.Errorf("a uint64 reads %q", got)
	}
	if _, ok := ProtoFields(nil).Field("value"); ok {
		t.Error("a nil message read a field")
	}
}

func TestJSONFieldsReadsStringsUnquotedAndNumbersAsWritten(t *testing.T) {
	f := JSONFields(json.RawMessage(`{"id":"a\"1","n":12345678901234567890,"f":1.50,"b":true,"o":{"id":"x"},"l":[1],"z":null}`))
	cases := []struct {
		name, want string
		ok         bool
	}{
		{"id", `a"1`, true},
		{"n", "12345678901234567890", true},
		{"f", "1.50", true},
		{"b", "true", true},
		{"o", "", false},
		{"l", "", false},
		{"z", "", false},
		{"missing", "", false},
	}
	for _, c := range cases {
		got, ok := f.Field(c.name)
		if got != c.want || ok != c.ok {
			t.Errorf("Field(%q) = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
	for _, raw := range []string{``, `null`, `[1]`, `"s"`, `{bad`} {
		if _, ok := JSONFields(json.RawMessage(raw)).Field("id"); ok {
			t.Errorf("%q read a field", raw)
		}
	}
}

func TestRequestFromIsFalseUntilATransportSetsIt(t *testing.T) {
	if _, ok := RequestFrom(context.Background()); ok {
		t.Fatal("a bare context has a request")
	}
	if _, ok := RequestFrom(WithRequest(context.Background(), nil)); ok {
		t.Fatal("a nil Fields counts as a request")
	}
	f, ok := RequestFrom(WithRequest(context.Background(), JSONFields(json.RawMessage(`{"id":"7"}`))))
	if id, _ := f.Field("id"); !ok || id != "7" {
		t.Fatalf("RequestFrom = %v, %v", f, ok)
	}
}
