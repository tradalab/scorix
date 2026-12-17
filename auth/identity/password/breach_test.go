package password

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type seenRequests struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (s *seenRequests) all() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reqs
}

func pwnedRange(t *testing.T, breached ...string) (*httptest.Server, *seenRequests) {
	t.Helper()
	seen := &seenRequests{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.mu.Lock()
		seen.reqs = append(seen.reqs, r)
		seen.mu.Unlock()
		prefix := strings.TrimPrefix(r.URL.Path, "/range/")
		var b strings.Builder
		for _, pw := range breached {
			sum := sha1.Sum([]byte(pw))
			d := strings.ToUpper(hex.EncodeToString(sum[:]))
			if d[:5] == prefix {
				fmt.Fprintf(&b, "%s:42\r\n", d[5:])
			}
		}
		fmt.Fprintf(&b, "%s:0\r\n", strings.Repeat("0", 35))
		_, _ = w.Write([]byte(b.String()))
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func TestTheRangeAPISeesOnlyAFiveDigitPrefixAndAsksForPadding(t *testing.T) {
	srv, seen := pwnedRange(t, "P@ssw0rd")
	h := HIBP{URL: srv.URL + "/range/"}
	if got, err := h.Breached(context.Background(), "P@ssw0rd"); err != nil || !got {
		t.Fatalf("a breached password = %v %v, want true", got, err)
	}
	if got, err := h.Breached(context.Background(), "a long passphrase nobody has used before 7d1c"); err != nil || got {
		t.Fatalf("an unseen password = %v %v, want false", got, err)
	}
	for _, r := range seen.all() {
		prefix := strings.TrimPrefix(r.URL.Path, "/range/")
		if len(prefix) != 5 || r.URL.RawQuery != "" || r.Header.Get("Add-Padding") != "true" {
			t.Errorf("the request %s %v sent more than a 5 digit prefix or no padding", r.URL, r.Header)
		}
	}
}

func TestAPaddingEntryWithCountZeroIsNotABreach(t *testing.T) {
	sum := sha1.Sum([]byte("padded"))
	d := strings.ToUpper(hex.EncodeToString(sum[:]))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%s:0\r\n", d[5:])
	}))
	defer srv.Close()
	if got, err := (HIBP{URL: srv.URL + "/"}).Breached(context.Background(), "padded"); err != nil || got {
		t.Fatalf("Breached = %v %v, want false", got, err)
	}
}

func TestAnUnreachableRangeAPIIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	if _, err := (HIBP{URL: srv.URL + "/"}).Breached(context.Background(), "whatever"); err == nil {
		t.Fatal("a 503 was taken as an answer")
	}
	srv.Close()
	if _, err := (HIBP{URL: srv.URL + "/"}).Breached(context.Background(), "whatever"); err == nil {
		t.Fatal("a closed server was taken as an answer")
	}
}
