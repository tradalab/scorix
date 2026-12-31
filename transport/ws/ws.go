// Package ws serves the streaming rpcs of a connect Mux to a browser over WebSocket, which is the
// only way a page can hold a stream it also writes to. Every gate of the Mux applies unchanged.
//
// A connection is one call: open <mount>/<pkg.Service>/<Method>. Each side sends JSON text frames,
// {"message": ...} for a message; an rpc that takes one message drops a client that has not sent it
// within 10s. The client sends {"end": {}} after its last one, and the server
// ends with {"end": {"error": {"code", "message"}, "metadata": {}}}, error absent after a clean end.
package ws

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"

	scorixconnect "github.com/tradalab/scorix/transport/connect"
	"github.com/tradalab/scorix/webreq"
)

// Subprotocol is what a client offers. A page cannot set headers, so it offers its access token
// beside it: new WebSocket(url, ["scorix.v1", "bearer." + token]).
const Subprotocol = "scorix.v1"

const (
	bearerPrefix = "bearer."
	flagEnd      = 0b10
	frameRoom    = 1 << 10
	writeWait    = 10 * time.Second
	lingerWait   = 2 * time.Second
	firstMessage = 10 * time.Second
)

// CloseError is the close code of a call that failed; the frame before it says how.
const CloseError = 4000

type Options struct {
	// Mux holds the streams; a unary rpc is refused, it needs no socket. Its ReadMaxBytes caps a message here too.
	Mux *scorixconnect.Mux
	// Origins are the page origins that may connect beside the server's own; any other is refused with 403.
	Origins []string
	// KeepAlive is how often a ping goes out; a client silent for two of them is gone. Zero means 30s.
	KeepAlive time.Duration
}

type Handler struct {
	opt      Options
	upgrader websocket.Upgrader
	mu       sync.Mutex
	live     map[*socket]struct{}
	closed   bool

	firstWait time.Duration
}

// New needs Options.Mux. Mount the Handler with server.Server.Stream under http.StripPrefix, since
// a socket outlives any in-flight cap.
func New(opt Options) (*Handler, error) {
	if opt.Mux == nil {
		return nil, errors.New("transport/ws: Options.Mux is required")
	}
	if opt.KeepAlive <= 0 {
		opt.KeepAlive = 30 * time.Second
	}
	return &Handler{opt: opt, live: map[*socket]struct{}{}, firstWait: firstMessage, upgrader: websocket.Upgrader{
		Subprotocols: []string{Subprotocol},
		CheckOrigin:  func(*http.Request) bool { return true },
	}}, nil
}

// Close ends every open call with close code 1001, so clients reconnect elsewhere, and refuses new
// ones. Call it when the server stops: http.Server does not wait for or close an upgraded connection.
func (h *Handler) Close() {
	h.mu.Lock()
	h.closed = true
	live := slices.Collect(maps.Keys(h.live))
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range live {
		wg.Go(func() { s.shut(websocket.CloseGoingAway, "the server is stopping") })
	}
	wg.Wait()
}

func (h *Handler) join(s *socket) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.live[s] = struct{}{}
	return true
}

func (h *Handler) leave(s *socket) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.live, s)
}

func (h *Handler) limit() int64 {
	if n := h.opt.Mux.ReadLimit(); n > 0 {
		return int64(n) + frameRoom
	}
	return 0
}

func (h *Handler) allows(r *http.Request) bool { return allowedOrigin(h.opt.Origins, r) }

func allowedOrigin(origins []string, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || slices.Contains(origins, origin) {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, webreq.Of(r).Host)
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	kind, known := h.opt.Mux.Kind(r.URL.Path)
	switch {
	case !known:
		http.NotFound(w, r)
		return
	case kind == connect.StreamTypeUnary:
		http.Error(w, r.URL.Path+" is not a stream; call it over HTTP", http.StatusBadRequest)
		return
	case !websocket.IsWebSocketUpgrade(r):
		w.Header().Set("Upgrade", "websocket")
		http.Error(w, "this endpoint takes a WebSocket upgrade", http.StatusUpgradeRequired)
		return
	case !h.allows(r):
		http.Error(w, "origin "+r.Header.Get("Origin")+" may not connect", http.StatusForbidden)
		return
	}
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	body, feed := io.Pipe()
	s := &socket{conn: conn, control: conn.WriteControl, feed: feed, cancel: cancel, alive: 2 * h.opt.KeepAlive, gone: make(chan struct{}), header: http.Header{}, status: http.StatusOK}
	defer func() { _ = conn.Close() }()
	if !h.join(s) {
		s.shut(websocket.CloseGoingAway, "the server is stopping")
		return
	}
	defer h.leave(s)
	go s.read(kind&connect.StreamTypeClient == 0, time.Now().Add(h.firstWait), h.limit())
	go s.ping(ctx, h.opt.KeepAlive)
	h.opt.Mux.ServeHTTP(s, asConnect(ctx, r, body))
	s.finish()
	select {
	case <-s.gone:
	case <-time.After(lingerWait):
	}
}

func asConnect(ctx context.Context, r *http.Request, body io.ReadCloser) *http.Request {
	out := r.Clone(ctx)
	out.Method, out.Body, out.ContentLength = http.MethodPost, body, -1
	out.Proto, out.ProtoMajor, out.ProtoMinor = "HTTP/2.0", 2, 0
	for name := range out.Header {
		if name == "Upgrade" || name == "Connection" || strings.HasPrefix(name, "Sec-Websocket-") || strings.HasSuffix(name, "-Encoding") {
			delete(out.Header, name)
		}
	}
	out.Header.Set("Content-Type", "application/connect+json")
	out.Header.Set("Connect-Protocol-Version", "1")
	for _, p := range websocket.Subprotocols(r) {
		if bearer, ok := strings.CutPrefix(p, bearerPrefix); ok && out.Header.Get("Authorization") == "" {
			out.Header.Set("Authorization", "Bearer "+bearer)
		}
	}
	return out
}

type socket struct {
	conn    *websocket.Conn
	control func(kind int, data []byte, deadline time.Time) error
	feed    *io.PipeWriter
	cancel  context.CancelFunc
	alive   time.Duration
	gone    chan struct{}

	header http.Header
	status int
	buf    bytes.Buffer
	ended  bool
}

type frame struct {
	Message json.RawMessage `json:"message,omitempty"`
	End     json.RawMessage `json:"end,omitempty"`
}

func (s *socket) shut(code int, why string) {
	_ = s.control(websocket.CloseMessage, websocket.FormatCloseMessage(code, why), time.Now().Add(writeWait))
	s.cancel()
}

func (s *socket) read(one bool, firstBy time.Time, limit int64) {
	defer close(s.gone)
	defer s.cancel()
	defer func() { _ = s.feed.CloseWithError(io.ErrUnexpectedEOF) }()
	s.conn.SetReadLimit(limit)
	done := false
	extend := func() error {
		if one && !done {
			return s.conn.SetReadDeadline(firstBy)
		}
		return s.conn.SetReadDeadline(time.Now().Add(s.alive))
	}
	s.conn.SetPongHandler(func(string) error { return extend() })
	for {
		_ = extend()
		kind, raw, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		var f frame
		if kind != websocket.TextMessage || json.Unmarshal(raw, &f) != nil || (f.Message == nil) == (f.End == nil) {
			s.shut(websocket.CloseUnsupportedData, `a frame is a JSON text {"message": ...} or {"end": {}}`)
			return
		}
		if f.Message != nil {
			if done {
				s.shut(websocket.ClosePolicyViolation, "a message after the last one this rpc takes")
				return
			}
			if _, err := s.feed.Write(envelope(f.Message)); err != nil {
				done = true
				continue
			}
		}
		if (f.End != nil || one) && !done {
			done = true
			_ = s.feed.Close()
		}
	}
}

func envelope(msg []byte) []byte {
	out := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(out[1:], uint32(len(msg)))
	return append(out, msg...)
}

func (s *socket) ping(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)) != nil {
				s.cancel()
				return
			}
		}
	}
}

func (s *socket) Header() http.Header { return s.header }

func (s *socket) WriteHeader(status int) { s.status = status }

func (s *socket) Flush() {}

func (s *socket) Write(b []byte) (int, error) {
	s.buf.Write(b)
	if s.status != http.StatusOK {
		return len(b), nil
	}
	for s.buf.Len() >= 5 {
		head := s.buf.Bytes()
		size := int(binary.BigEndian.Uint32(head[1:5]))
		if s.buf.Len() < 5+size {
			break
		}
		flags, payload := head[0], head[5:5+size]
		f := frame{Message: payload}
		if flags&flagEnd != 0 {
			f = frame{End: payload}
		}
		if err := s.send(f); err != nil {
			return 0, err
		}
		s.buf.Next(5 + size)
	}
	return len(b), nil
}

func (s *socket) send(f frame) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := s.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		s.cancel()
		return err
	}
	if f.End != nil {
		s.ended = true
		_ = s.feed.Close()
		code, why := websocket.CloseNormalClosure, ""
		var end struct {
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(f.End, &end) == nil && end.Error != nil {
			code, why = CloseError, end.Error.Code
		}
		_ = s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, why), time.Now().Add(writeWait))
	}
	return nil
}

func (s *socket) finish() {
	if s.ended {
		return
	}
	end, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code": connect.CodeInternal.String(), "message": "the stream could not start: " + http.StatusText(s.status),
	}})
	_ = s.send(frame{End: end})
}
