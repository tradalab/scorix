// Package slowbody ends the read of a request body whose sender has stopped or only drips.
package slowbody

import (
	"context"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

type tooSlow struct{}

func (tooSlow) Error() string        { return "the request body did not arrive in time" }
func (tooSlow) HTTPStatus() int      { return http.StatusRequestTimeout }
func (tooSlow) Is(target error) bool { return target == os.ErrDeadlineExceeded }

// Err is what a body read past its deadline fails with; it answers 408.
var Err error = tooSlow{}

type key struct{}

type body struct {
	io.ReadCloser
	set  func(time.Time) error
	h1   bool
	hold time.Duration

	mu    sync.Mutex
	until time.Time
	armed bool
	ended bool
	late  bool

	waiting time.Time
	timer   *time.Timer
}

// Guard bounds each wait for more of r's body by stall, zero or less being no bound, until the
// returned func runs. A stream is only marked, so its handler may still call Until.
func Guard(w http.ResponseWriter, r *http.Request, stall time.Duration, stream bool) (*http.Request, func()) {
	if r.Body == nil || r.Body == http.NoBody {
		return r, func() {}
	}
	b := &body{ReadCloser: r.Body, set: http.NewResponseController(w).SetReadDeadline, h1: r.ProtoMajor == 1, hold: max(stall, 0), armed: !stream}
	r = r.WithContext(context.WithValue(r.Context(), key{}, b))
	r.Body = b
	b.mu.Lock()
	defer b.mu.Unlock()
	b.early()
	return r, b.end
}

// Until also bounds the whole of r's body by t, keeping the stall of a Guard around it.
func Until(w http.ResponseWriter, r *http.Request, t time.Time) (*http.Request, func()) {
	b, ok := r.Context().Value(key{}).(*body)
	done := func() {}
	if !ok {
		if r, done = Guard(w, r, 0, true); r.Body == nil || r.Body == http.NoBody {
			return r, done
		}
		b = r.Body.(*body)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.until, b.armed = t, true
	b.early()
	return r, done
}

func (b *body) early() {
	if at := b.deadline(); b.h1 && !at.IsZero() {
		_ = b.set(at)
	}
}

func (b *body) deadline() time.Time {
	if !b.armed || b.ended {
		return time.Time{}
	}
	at := b.until
	if b.hold > 0 {
		if next := time.Now().Add(b.hold); at.IsZero() || next.Before(at) {
			at = next
		}
	}
	return at
}

func (b *body) Read(p []byte) (int, error) {
	b.mu.Lock()
	at := b.deadline()
	if b.late = b.late || !at.IsZero() && !time.Now().Before(at); b.late {
		b.mu.Unlock()
		return 0, Err
	}
	if !at.IsZero() {
		b.wait(at)
	}
	b.mu.Unlock()
	n, err := b.ReadCloser.Read(p)
	if at.IsZero() {
		return n, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.waiting = time.Time{}
	if b.timer != nil {
		b.timer.Stop()
	}
	if err != nil && err != io.EOF && !time.Now().Before(at) {
		b.late = true
		return n, Err
	}
	return n, err
}

func (b *body) wait(at time.Time) {
	if b.h1 {
		_ = b.set(at)
		return
	}
	b.waiting = at
	if b.timer == nil {
		b.timer = time.AfterFunc(time.Until(at), b.expire)
		return
	}
	b.timer.Reset(time.Until(at))
}

func (b *body) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.ended && !b.waiting.IsZero() && !time.Now().Before(b.waiting) {
		_ = b.set(time.Unix(1, 0))
	}
}

func (b *body) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.ended = true
	if b.timer != nil {
		b.timer.Stop()
	}
}
