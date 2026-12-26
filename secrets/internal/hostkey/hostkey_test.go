package hostkey

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tradalab/scorix/internal/nativecall"
)

type phone struct {
	hasKey  bool
	refusal string
}

func (p *phone) install(t *testing.T) (keyFile string) {
	t.Helper()
	dir := t.TempDir()
	for _, env := range []string{"XDG_CONFIG_HOME", "HOME", "AppData"} {
		t.Setenv(env, dir)
	}
	nativecall.Install(func(call []byte) {
		var req struct {
			ID     uint64
			Method string
			Args   struct{ Data []byte }
		}
		if err := json.Unmarshal(call, &req); err != nil {
			t.Error(err)
		}
		reply := nativecall.Reply{ID: req.ID, OK: true}
		data := bytes.TrimPrefix(req.Args.Data, []byte("sealed "))
		switch {
		case p.refusal != "":
			reply.OK, reply.Code = false, p.refusal
		case req.Method == "seal":
			p.hasKey = true
			data = append([]byte("sealed "), req.Args.Data...)
		case !p.hasKey:
			reply.OK, reply.Code = false, "not_found"
		}
		reply.Data, _ = json.Marshal(map[string][]byte{"data": data})
		raw, _ := json.Marshal(reply)
		go nativecall.Deliver(raw)
	}, func([]byte) {})
	t.Cleanup(func() { nativecall.Install(nil, nil) })
	keyFile, err := keyPath("com.example.notes")
	if err != nil {
		t.Fatal(err)
	}
	return keyFile
}

func TestTheKeyIsWrittenOnlySealedAndReadBack(t *testing.T) {
	keyFile := (&phone{}).install(t)
	if _, err := Get("com.example.notes"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before the first key: %v", err)
	}
	if err := Set("com.example.notes", "master"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil || string(raw) != "sealed master" {
		t.Fatalf("on disk %q, %v; want what the host sealed", raw, err)
	}
	if got, err := Get("com.example.notes"); err != nil || got != "master" {
		t.Errorf("read back %q, %v", got, err)
	}
}

func TestAKeyFileFromAnotherPhoneIsSetAsideSoTheAppCanStartOver(t *testing.T) {
	keyFile := (&phone{}).install(t)
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte("sealed elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Get("com.example.notes"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want the app told to make a key", err)
	}
	if kept, err := os.ReadFile(keyFile + ".lost"); err != nil || string(kept) != "sealed elsewhere" {
		t.Errorf("the old file is gone: %q, %v", kept, err)
	}
}

func TestAKeystoreThatFailsNeverCostsTheKeyFile(t *testing.T) {
	host := &phone{}
	keyFile := host.install(t)
	if err := Set("com.example.notes", "master"); err != nil {
		t.Fatal(err)
	}
	host.refusal = "failed"
	if _, err := Get("com.example.notes"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want the failure and not a new key", err)
	}
	if _, err := os.Stat(keyFile); err != nil {
		t.Errorf("the key file is gone after a failure that may pass: %v", err)
	}
}
