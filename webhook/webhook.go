// Package webhook signs and verifies webhooks the Standard Webhooks way: HMAC-SHA256 over
// "<id>.<timestamp>.<body>", carried in the webhook-id, webhook-timestamp and webhook-signature headers.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
)

const (
	HeaderID        = "Webhook-Id"
	HeaderTimestamp = "Webhook-Timestamp"
	HeaderSignature = "Webhook-Signature"
)

// Tolerance is how far a timestamp may be from now, either way, when Verifier.Tolerance is zero.
const Tolerance = 5 * time.Minute

const maxBody = 1 << 20

// ParseSecret reads a "whsec_<base64>" secret, or a bare base64 one.
func ParseSecret(s string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "whsec_"))
	if err != nil || len(key) < 16 {
		return nil, errors.New("webhook: a secret is whsec_ and at least 16 bytes of base64")
	}
	return key, nil
}

func mac(key []byte, id string, ts int64, body []byte) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(h, "%s.%d.", id, ts)
	_, _ = h.Write(body)
	return h.Sum(nil)
}

// Sign sets the three headers on h for body; with several secrets, as while rotating one, the
// signature header carries one signature per secret.
func Sign(h http.Header, id string, at time.Time, body []byte, secrets ...[]byte) {
	ts := at.Unix()
	sigs := make([]string, 0, len(secrets))
	for _, k := range secrets {
		sigs = append(sigs, "v1,"+base64.StdEncoding.EncodeToString(mac(k, id, ts, body)))
	}
	h.Set(HeaderID, id)
	h.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	h.Set(HeaderSignature, strings.Join(sigs, " "))
}

// Verifier checks webhooks from one Source. Any of Secrets may have signed, so a sender can
// rotate; Replay, when set, refuses a webhook-id seen within the tolerance window.
type Verifier struct {
	Source    string
	Secrets   [][]byte
	Replay    kernel.ReplayStore
	Tolerance time.Duration
	now       func() time.Time
}

// Verify checks h's signature over body; an error is a fault the sender can read.
func (v Verifier) Verify(ctx context.Context, h http.Header, body []byte) error {
	key, token, err := v.check(ctx, h, body)
	if token != "" {
		v.settled(ctx, v.Replay.Keep(context.WithoutCancel(ctx), key, token, kernel.Replayed{Sum: sha256.Sum256(body)}))
	}
	return err
}

func (v Verifier) settled(ctx context.Context, err error) {
	if err != nil {
		observe.Log(ctx).Warn("webhook: the replay store did not take the outcome, so a retry may be refused or run again", "source", v.Source, "err", err)
	}
}

func (v Verifier) check(ctx context.Context, h http.Header, body []byte) (key, token string, err error) {
	id, rawTS, sigs := h.Get(HeaderID), h.Get(HeaderTimestamp), h.Get(HeaderSignature)
	if id == "" || rawTS == "" || sigs == "" {
		return "", "", fault.New(fault.CodeUnauthenticated, "the webhook headers are missing")
	}
	ts, err := strconv.ParseInt(rawTS, 10, 64)
	if err != nil {
		return "", "", fault.New(fault.CodeUnauthenticated, "the webhook timestamp is not a number")
	}
	now := time.Now
	if v.now != nil {
		now = v.now
	}
	tol := v.Tolerance
	if tol <= 0 {
		tol = Tolerance
	}
	if d := now().Sub(time.Unix(ts, 0)); d > tol || d < -tol {
		return "", "", fault.New(fault.CodeUnauthenticated, "the webhook timestamp is outside the tolerance window")
	}
	if !v.signed(id, ts, body, sigs) {
		return "", "", fault.New(fault.CodeUnauthenticated, "no webhook signature matches")
	}
	if v.Replay == nil {
		return "", "", nil
	}
	key = "webhook:" + v.Source + ":" + id
	token, prior, err := v.Replay.Claim(ctx, key, sha256.Sum256(body))
	if prior != nil || errors.Is(err, kernel.ErrInFlight) {
		return "", "", fault.New(fault.CodeUnauthenticated, "this webhook-id was already delivered")
	}
	if err != nil {
		return "", "", fault.Wrap(fault.CodeUnavailable, err)
	}
	return key, token, nil
}

func (v Verifier) signed(id string, ts int64, body []byte, header string) bool {
	for sig := range strings.FieldsSeq(header) {
		raw, ok := strings.CutPrefix(sig, "v1,")
		if !ok {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			continue
		}
		for _, k := range v.Secrets {
			if hmac.Equal(got, mac(k, id, ts, body)) {
				return true
			}
		}
	}
	return false
}

type verifiedKey struct{}

type verified struct {
	source string
	err    error
}

// Wrap verifies each request that carries a webhook-id before next reads it, and leaves the
// outcome in the request context for Authenticator; the body is handed on unchanged.
func (v Verifier) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderID) == "" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		_ = r.Body.Close()
		if err == nil && len(body) > maxBody {
			err = fault.New(fault.CodeInvalid, "the webhook body is too large")
		}
		var key, token string
		if err == nil {
			key, token, err = v.check(r.Context(), r.Header, body)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := &statusRecorder{ResponseWriter: w}
		served := false
		defer func() {
			if token == "" {
				return
			}
			ctx := context.WithoutCancel(r.Context())
			if served && rec.code < http.StatusBadRequest {
				v.settled(ctx, v.Replay.Keep(ctx, key, token, kernel.Replayed{Sum: sha256.Sum256(body)}))
				return
			}
			v.settled(ctx, v.Replay.Drop(ctx, key, token))
		}()
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), verifiedKey{}, verified{v.Source, err})))
		served = true
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Authenticator names a call Verifier.Wrap verified Principal{Service, "webhook:<source>"}. A
// call with no webhook-id is kernel.ErrNotMine; one that failed verification is refused.
type Authenticator struct{}

func (Authenticator) Authenticate(ctx context.Context, call kernel.Call) (context.Context, error) {
	if call.Header.Get(HeaderID) == "" {
		return nil, kernel.ErrNotMine
	}
	got, ok := ctx.Value(verifiedKey{}).(verified)
	if !ok {
		return nil, fault.New(fault.CodeUnauthenticated, "this endpoint takes no webhooks")
	}
	if got.err != nil {
		return nil, got.err
	}
	ctx = kernel.WithVia(ctx, kernel.ViaWebhook)
	return kernel.WithPrincipal(ctx, kernel.Principal{Kind: kernel.Service, ID: "webhook:" + got.source}), nil
}
