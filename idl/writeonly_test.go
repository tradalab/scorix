package idl

import (
	"strings"
	"testing"
)

const writeOnlyHead = `syntax = "proto3";
package acme;
import "scorix/v1/annotations.proto";
message Owner { string name = 1; }
message Key {
  string id = 1;
  string secret = 2 [(scorix.v1.field) = { write_only: true }];
}
message View { string id = 1; }
`

func TestAWriteOnlyFieldIsRead(t *testing.T) {
	f, err := Parse("app.proto", writeOnlyHead+"service S { rpc Put (Key) returns (Key); }")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range f.Messages {
		for _, fl := range m.Fields {
			if want := m.Name == "Key" && fl.Name == "secret"; fl.WriteOnly != want {
				t.Errorf("%s.%s write_only = %v, want %v", m.Name, fl.Name, fl.WriteOnly, want)
			}
		}
	}
}

func TestWriteOnlyTakesOnlyASingleScalarOrBytes(t *testing.T) {
	for name, decl := range map[string]string{
		"repeated": `repeated string tokens = 3 [(scorix.v1.field) = { write_only: true }];`,
		"message":  `Owner owner = 3 [(scorix.v1.field) = { write_only: true }];`,
	} {
		src := strings.Replace(writeOnlyHead, `string id = 1;
  string secret`, `string id = 1;
  `+decl+`
  string secret`, 1)
		refused(t, name, src+"service S { rpc Put (Key) returns (View); }", "is write_only but not a single scalar or bytes")
	}
	bytes := strings.Replace(writeOnlyHead, `string secret = 2`, `bytes secret = 2`, 1)
	if _, err := Parse("app.proto", bytes+"service S { rpc Put (Key) returns (View); }"); err != nil {
		t.Fatalf("write_only bytes: %v", err)
	}
}

func TestAWriteOnlyFieldInAMessageOnlyEverAnsweredIsRefused(t *testing.T) {
	refused(t, "response only", writeOnlyHead+"service S { rpc Get (View) returns (Key); }", "Key.secret is write_only but Key is only ever part of a response")
	if _, err := Parse("app.proto", writeOnlyHead+"service S { rpc Get (View) returns (Key); rpc Put (Key) returns (View); }"); err != nil {
		t.Fatalf("a message both sent and answered: %v", err)
	}
}
