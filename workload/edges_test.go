package workload

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestAReloadThatFailsKeepsTheCertificateInUse(t *testing.T) {
	dir, root := t.TempDir(), newCA(t)
	f := root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour))
	s, err := f.source()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	defer func() { clock = time.Now }()
	for i, broken := range []struct{ path, text string }{{f.Key, "not a key"}, {f.CA, "not pem"}} {
		root.svid(t, dir, "billing", billing, time.Now().Add(time.Hour))
		if err := os.WriteFile(broken.path, []byte(broken.text), 0o600); err != nil {
			t.Fatal(err)
		}
		clock = func() time.Time { return now.Add(time.Duration(i+2) * 2 * time.Second) }
		got, err := s.get()
		if err != nil || got == nil {
			t.Fatalf("%s half-written: %v", broken.path, err)
		}
	}
	if err := os.Remove(f.CA); err != nil {
		t.Fatal(err)
	}
	clock = func() time.Time { return now.Add(time.Minute) }
	if got, err := s.get(); err != nil || got == nil {
		t.Fatalf("CA removed mid-rotation: %v", err)
	}
}

func TestCaptureLetsAPlainRequestThrough(t *testing.T) {
	ran := false
	h := Capture(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { ran = true }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if !ran {
		t.Fatal("a request without TLS did not reach the handler")
	}
}
