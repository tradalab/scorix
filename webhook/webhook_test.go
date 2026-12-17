package webhook

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

var (
	oldKey = []byte("0123456789abcdef0123456789abcdef")
	newKey = []byte("fedcba9876543210fedcba9876543210")
)

func signed(id string, at time.Time, body string, keys ...[]byte) http.Header {
	h := http.Header{}
	Sign(h, id, at, []byte(body), keys...)
	return h
}

func TestVerifyTakesAnySecretAndRefusesTamperingStaleAndReplay(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	replay, _ := kernel.NewMemoryReplay(time.Hour)
	v := Verifier{Source: "billing", Secrets: [][]byte{newKey, oldKey}, Replay: replay, now: func() time.Time { return now }}
	ctx := context.Background()
	if err := v.Verify(ctx, signed("m1", now, "{}", oldKey), []byte("{}")); err != nil {
		t.Fatalf("the old secret during rotation: %v", err)
	}
	if err := v.Verify(ctx, signed("m1", now, "{}", oldKey), []byte("{}")); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("a replay: %v", err)
	}
	other := []byte("ffffffffffffffffffffffffffffffff")
	for name, c := range map[string]struct {
		h    http.Header
		body string
	}{
		"tampered body": {signed("m2", now, "{}", newKey), `{"x":1}`},
		"stale":         {signed("m3", now.Add(-6*time.Minute), "{}", newKey), "{}"},
		"future":        {signed("m4", now.Add(6*time.Minute), "{}", newKey), "{}"},
		"wrong secret":  {signed("m5", now, "{}", other), "{}"},
		"no headers":    {http.Header{}, "{}"},
	} {
		if err := v.Verify(ctx, c.h, []byte(c.body)); fault.CodeOf(err) != fault.CodeUnauthenticated {
			t.Errorf("%s: %v", name, err)
		}
	}
	two := signed("m6", now, "{}", other, newKey)
	if !strings.Contains(two.Get(HeaderSignature), " ") {
		t.Fatalf("two secrets gave one signature: %q", two.Get(HeaderSignature))
	}
	if err := v.Verify(ctx, two, []byte("{}")); err != nil {
		t.Fatalf("one good signature among two: %v", err)
	}
}

func TestWrapLetsTheAuthenticatorNameTheSourceAndKeepsTheBody(t *testing.T) {
	v := Verifier{Source: "billing", Secrets: [][]byte{newKey}}
	var got kernel.Principal
	var gotErr error
	var body string
	srv := httptest.NewServer(v.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		ctx, err := Authenticator{}.Authenticate(r.Context(), kernel.Call{Header: r.Header})
		gotErr = err
		if err == nil {
			got, _ = kernel.PrincipalFrom(ctx)
		}
	})))
	defer srv.Close()
	send := func(h http.Header, b string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(b))
		for k, vs := range h {
			req.Header[k] = vs
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
	}
	send(signed("a", time.Now(), `{"ok":true}`, newKey), `{"ok":true}`)
	if gotErr != nil || got.ID != "webhook:billing" || got.Kind != kernel.Service || body != `{"ok":true}` {
		t.Fatalf("got %v %v body %q", got, gotErr, body)
	}
	send(signed("b", time.Now(), `{}`, newKey), `{"forged":1}`)
	if fault.CodeOf(gotErr) != fault.CodeUnauthenticated {
		t.Fatalf("a forged body passed: %v", gotErr)
	}
	send(http.Header{}, "{}")
	if !errors.Is(gotErr, kernel.ErrNotMine) {
		t.Fatalf("a plain call was not left to the next authenticator: %v", gotErr)
	}
	if _, err := (Authenticator{}).Authenticate(context.Background(), kernel.Call{Header: signed("c", time.Now(), "{}", newKey)}); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("a webhook header without Wrap passed: %v", err)
	}
}

func TestParseSecretTakesTheWhsecForm(t *testing.T) {
	k, err := ParseSecret("whsec_" + base64.StdEncoding.EncodeToString(oldKey))
	if err != nil || string(k) != string(oldKey) {
		t.Fatalf("%q %v", k, err)
	}
	if _, err := ParseSecret("whsec_c2hvcnQ="); err == nil {
		t.Fatal("a 5-byte secret was taken")
	}
}

func TestADeliveryWithAnEmptyIDIsRefusedEvenWhenSigned(t *testing.T) {
	v := Verifier{Secrets: [][]byte{newKey}}
	if err := v.Verify(context.Background(), signed("", time.Now(), "{}", newKey), []byte("{}")); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Fatalf("an empty webhook-id passed: %v", err)
	}
}

func TestWrapRefusesABodyOverTheLimitEvenWhenSigned(t *testing.T) {
	v := Verifier{Source: "billing", Secrets: [][]byte{newKey}}
	big := strings.Repeat("a", maxBody+1)
	var gotErr error
	h := v.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, gotErr = Authenticator{}.Authenticate(r.Context(), kernel.Call{Header: r.Header})
	}))
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(big))
	for k, vs := range signed("big", time.Now(), big, newKey) {
		req.Header[k] = vs
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
	if fault.CodeOf(gotErr) != fault.CodeInvalid {
		t.Fatalf("an oversized body passed: %v", gotErr)
	}
}

func TestASenderRetryRunsAgainWhenTheHandlerFailedButNotOnceItSucceeded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	replay, _ := kernel.NewMemoryReplay(time.Hour)
	v := Verifier{Source: "billing", Secrets: [][]byte{newKey}, Replay: replay, now: func() time.Time { return now }}
	status := http.StatusInternalServerError
	h := v.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := (Authenticator{}).Authenticate(r.Context(), kernel.Call{Header: r.Header}); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
	}))
	deliver := func() int {
		r := httptest.NewRequest(http.MethodPost, "/hook", strings.NewReader("{}"))
		r.Header = signed("m1", now, "{}", newKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if got := deliver(); got != http.StatusInternalServerError {
		t.Fatalf("first delivery = %d", got)
	}
	status = http.StatusOK
	if got := deliver(); got != http.StatusOK {
		t.Fatalf("a retry after the handler failed was refused: %d", got)
	}
	if got := deliver(); got != http.StatusUnauthorized {
		t.Fatalf("a replay after success ran again: %d", got)
	}
}

type ctxReplay struct{ kernel.ReplayStore }

func (s ctxReplay) Keep(ctx context.Context, key, token string, r kernel.Replayed) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.ReplayStore.Keep(ctx, key, token, r)
}

func (s ctxReplay) Drop(ctx context.Context, key, token string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.ReplayStore.Drop(ctx, key, token)
}

func TestASenderThatHangsUpStillSettlesItsDelivery(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	memory, _ := kernel.NewMemoryReplay(time.Hour)
	v := Verifier{Source: "billing", Secrets: [][]byte{newKey}, Replay: ctxReplay{memory}, now: func() time.Time { return now }}
	ran, status, hangUp := 0, http.StatusInternalServerError, context.CancelFunc(nil)
	h := v.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := (Authenticator{}).Authenticate(r.Context(), kernel.Call{Header: r.Header}); err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ran++
		hangUp()
		w.WriteHeader(status)
	}))
	deliver := func() int {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		hangUp = cancel
		r := httptest.NewRequest(http.MethodPost, "/hook", strings.NewReader("{}")).WithContext(ctx)
		r.Header = signed("m1", now, "{}", newKey)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	deliver()
	status = http.StatusOK
	if got := deliver(); got != http.StatusOK || ran != 2 {
		t.Fatalf("the retry of a failed delivery got %d after %d runs", got, ran)
	}
	if got := deliver(); got != http.StatusUnauthorized || ran != 2 {
		t.Fatalf("a replay after success got %d after %d runs", got, ran)
	}
}
