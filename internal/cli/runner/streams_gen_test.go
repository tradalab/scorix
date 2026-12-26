package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const streamsProto = `syntax = "proto3";
package acme.chat;
enum Mood { MOOD_UNSPECIFIED = 0; HAPPY = 1; }
message Part { string text = 1; }
message Say {
  string room_id = 1;
  int64 seq = 2;
  bytes blob = 3;
  Mood mood = 4;
  repeated Mood moods = 5;
  map<string, Part> parts = 6;
  optional int32 reply_to = 7;
  repeated Say quoted = 8;
  string odd = 9 [json_name = "odd-one"];
}
message Nothing {}
message Unused { string x = 1; }
service Chat {
  rpc Talk (stream Say) returns (stream Say);
  rpc Watch (Nothing) returns (stream Say);
  rpc Upload (stream Say) returns (Nothing);
  rpc Get (Unused) returns (Unused);
}
service Plain { rpc Get (Unused) returns (Unused); }
`

func genStreams(t *testing.T, proto string) (string, GenerateStreamsOptions, error) {
	t.Helper()
	dir := t.TempDir()
	opt := GenerateStreamsOptions{Proto: filepath.Join(dir, "chat.proto"), Out: filepath.Join(dir, "web", "chat.streams.ts")}
	if err := os.WriteFile(opt.Proto, []byte(proto), 0o600); err != nil {
		t.Fatal(err)
	}
	err := GenerateStreams(context.Background(), opt)
	raw, _ := os.ReadFile(opt.Out)
	return string(raw), opt, err
}

func TestGenerateStreamsTypesEachMessageTheWayItCrossesTheWire(t *testing.T) {
	ts, _, err := genStreams(t, streamsProto)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  roomId?: string;", "  seq?: string;", "  blob?: string;", "  replyTo?: number;", "  quoted?: Say[];", `  "odd-one"?: string;`,
		`  mood?: "MOOD_UNSPECIFIED" | "HAPPY" | number;`, `  moods?: ("MOOD_UNSPECIFIED" | "HAPPY" | number)[];`,
		"  parts?: Record<string, Part>;", "export interface Part {", "export type Nothing = Record<string, never>;",
		"export function chatStreams(options: StreamOptions)",
		"talk(call: CallOptions = {}): BidiStream<Say, Say>", "watch(request: Nothing, call: CallOptions = {}): ServerStream<Say>",
		"upload(call: CallOptions = {}): ClientStream<Say, Nothing>", `"/acme.chat.Chat/Talk"`,
	} {
		if !strings.Contains(ts, want) {
			t.Errorf("no %q in:\n%s", want, ts)
		}
	}
	for _, no := range []string{"Unused", "plainStreams", "get("} {
		if strings.Contains(ts, no) {
			t.Errorf("%q is generated, though no stream uses it", no)
		}
	}
}

func TestGenerateStreamsCheckIsCleanRightAfterGeneratingAndReportsAnEdit(t *testing.T) {
	_, opt, err := genStreams(t, streamsProto)
	if err != nil {
		t.Fatal(err)
	}
	opt.Check = true
	if err := GenerateStreams(context.Background(), opt); err != nil {
		t.Fatalf("right after generating: %v", err)
	}
	if err := os.WriteFile(opt.Out, []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := GenerateStreams(context.Background(), opt); err == nil {
		t.Error("an edited file passes --check")
	}
}

func TestGenerateStreamsRefusesWhatItCannotWrite(t *testing.T) {
	for want, proto := range map[string]string{
		"no streaming rpc": `syntax = "proto3"; package a.b; message M { string x = 1; } service S { rpc Get (M) returns (M); }`,
		"message Promise":  `syntax = "proto3"; package a.b; message Promise { string x = 1; } service S { rpc Get (Promise) returns (stream Promise); }`,
	} {
		if _, _, err := genStreams(t, proto); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if err := GenerateStreams(context.Background(), GenerateStreamsOptions{Proto: "x"}); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Errorf("without --out: %v", err)
	}
}
