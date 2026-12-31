package ws

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"

	scorixconnect "github.com/tradalab/scorix/transport/connect"
)

// TunnelSubprotocol is what a tunnel client offers; NewClient does.
const TunnelSubprotocol = "scorix.tunnel.v1"

const (
	kindRequest  byte = 1
	kindResponse byte = 2
	kindCancel   byte = 3

	limitHeader = "Scorix-Tunnel-Read-Limit"

	tunnelHead     = 13
	tunnelHeadMax  = 64 << 10
	tunnelMaxCalls = 64
)

var callHeaders = []string{
	"Accept", "Accept-Encoding", "Authorization", "Baggage", "Connect-Protocol-Version", "Connect-Timeout-Ms",
	"Content-Encoding", "Content-Type", "Idempotency-Key", "Traceparent", "Tracestate", "User-Agent",
}

var errHeadTooLong = errors.New("transport/ws: a tunnel frame head is too long")

type tunnelRequest struct {
	Method string      `json:"method"`
	Path   string      `json:"path"`
	Query  string      `json:"query,omitempty"`
	Header http.Header `json:"header,omitempty"`
}

type tunnelResponse struct {
	Status int         `json:"status"`
	Header http.Header `json:"header,omitempty"`
}

func encodeFrame(kind byte, id uint64, head any, body []byte) ([]byte, error) {
	var raw []byte
	if head != nil {
		var err error
		if raw, err = json.Marshal(head); err != nil {
			return nil, err
		}
	}
	if len(raw) > tunnelHeadMax {
		return nil, fmt.Errorf("%w: %d bytes, over %d", errHeadTooLong, len(raw), tunnelHeadMax)
	}
	out := make([]byte, tunnelHead, tunnelHead+len(raw)+len(body))
	out[0] = kind
	binary.BigEndian.PutUint64(out[1:9], id)
	binary.BigEndian.PutUint32(out[9:13], uint32(len(raw)))
	return append(append(out, raw...), body...), nil
}

func decodeFrame(raw []byte, head any) (kind byte, id uint64, body []byte, err error) {
	if len(raw) < tunnelHead {
		return 0, 0, nil, errors.New("a tunnel frame is shorter than its header")
	}
	kind, id = raw[0], binary.BigEndian.Uint64(raw[1:9])
	n := int(binary.BigEndian.Uint32(raw[9:13]))
	if n > tunnelHeadMax || n > len(raw)-tunnelHead {
		return 0, 0, nil, errors.New("a tunnel frame head is longer than the frame")
	}
	if n > 0 && head != nil {
		if err := json.Unmarshal(raw[tunnelHead:tunnelHead+n], head); err != nil {
			return 0, 0, nil, err
		}
	}
	return kind, id, raw[tunnelHead+n:], nil
}

type TunnelOptions struct {
	// Mux serves every call; each one passes all of its gates. A stream or a gRPC call is refused.
	Mux *scorixconnect.Mux
	// Admit runs on the upgrade request; an error refuses the socket with 401 and its text.
	Admit func(*http.Request) error
	// Origins are the page origins that may connect beside the server's own; any other is refused with 403.
	Origins []string
	// Headers names what a call may set itself beside Authorization, Idempotency-Key, tracing and
	// Connect's own; a call naming any other is refused. Never name one a proxy in front vouches for.
	Headers []string
	// KeepAlive is how often a ping goes out; a client silent for two of them is gone. Zero means 30s.
	KeepAlive time.Duration
	// MaxCalls caps the calls one socket runs at once; one more is answered 429. Zero means 64.
	MaxCalls int
	// Shed wraps every call so it counts toward the server's caps; pass server.Server.Shed. Nil leaves
	// a call capped only by MaxCalls.
	Shed func(http.Handler) http.Handler
}

// Tunnel carries unary Connect calls over one WebSocket each client holds, many at a time, answered
// by id. A call carries the upgrade request's headers under its own, which TunnelOptions.Headers limits.
type Tunnel struct {
	opt      TunnelOptions
	calls    http.Handler
	settable map[string]bool
	upgrader websocket.Upgrader
	mu       sync.Mutex
	live     map[*tunnelConn]struct{}
	closed   bool
}

// NewTunnel needs TunnelOptions.Mux. Mount the Tunnel with server.Server.Stream, since a socket
// outlives any in-flight cap.
func NewTunnel(opt TunnelOptions) (*Tunnel, error) {
	if opt.Mux == nil {
		return nil, errors.New("transport/ws: TunnelOptions.Mux is required")
	}
	if opt.KeepAlive <= 0 {
		opt.KeepAlive = 30 * time.Second
	}
	if opt.MaxCalls <= 0 {
		opt.MaxCalls = tunnelMaxCalls
	}
	var calls http.Handler = opt.Mux
	if opt.Shed != nil {
		calls = opt.Shed(calls)
	}
	settable := map[string]bool{}
	for _, name := range slices.Concat(callHeaders, opt.Headers) {
		settable[http.CanonicalHeaderKey(name)] = true
	}
	return &Tunnel{opt: opt, calls: calls, settable: settable, live: map[*tunnelConn]struct{}{}, upgrader: websocket.Upgrader{
		Subprotocols: []string{TunnelSubprotocol},
		CheckOrigin:  func(*http.Request) bool { return true },
	}}, nil
}

// Close ends every socket with close code 1001 and refuses new ones; calls still running are cancelled.
func (t *Tunnel) Close() {
	t.mu.Lock()
	t.closed = true
	live := slices.Collect(maps.Keys(t.live))
	t.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range live {
		wg.Go(func() { c.shut(websocket.CloseGoingAway, "the server is stopping") })
	}
	wg.Wait()
}

func (t *Tunnel) join(c *tunnelConn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.live[c] = struct{}{}
	return true
}

func (t *Tunnel) leave(c *tunnelConn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.live, c)
}

func (t *Tunnel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case !websocket.IsWebSocketUpgrade(r):
		w.Header().Set("Upgrade", "websocket")
		http.Error(w, "this endpoint takes a WebSocket upgrade", http.StatusUpgradeRequired)
		return
	case !slices.Contains(websocket.Subprotocols(r), TunnelSubprotocol):
		http.Error(w, "offer the subprotocol "+TunnelSubprotocol, http.StatusBadRequest)
		return
	case !allowedOrigin(t.opt.Origins, r):
		http.Error(w, "origin "+r.Header.Get("Origin")+" may not connect", http.StatusForbidden)
		return
	}
	if t.opt.Admit != nil {
		if err := t.opt.Admit(r); err != nil {
			refuse(w, http.StatusUnauthorized, connect.CodeUnauthenticated, err.Error())
			return
		}
	}
	reply := http.Header{}
	if n := t.opt.Mux.ReadLimit(); n > 0 {
		reply.Set(limitHeader, strconv.Itoa(n))
	}
	conn, err := t.upgrader.Upgrade(w, r, reply)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &tunnelConn{t: t, conn: conn, ctx: ctx, cancel: cancel, base: baseHeader(r.Header), peer: readLimit(r.Header), remote: r.RemoteAddr, host: r.Host, calls: map[uint64]context.CancelFunc{}}
	if !t.join(c) {
		c.shut(websocket.CloseGoingAway, "the server is stopping")
		return
	}
	defer t.leave(c)
	go keepPinging(ctx, conn, t.opt.KeepAlive, c.stop)
	c.read()
	c.wg.Wait()
}

func readLimit(h http.Header) int {
	n, err := strconv.Atoi(h.Get(limitHeader))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func baseHeader(h http.Header) http.Header {
	out := h.Clone()
	for name := range out {
		if name == "Upgrade" || name == "Connection" || strings.HasPrefix(name, "Sec-Websocket-") || strings.HasSuffix(name, "-Encoding") {
			delete(out, name)
		}
	}
	return out
}

func keepPinging(ctx context.Context, conn *websocket.Conn, every time.Duration, gone func()) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)) != nil {
				gone()
				return
			}
		}
	}
}

type tunnelConn struct {
	t      *Tunnel
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	base   http.Header
	peer   int
	remote string
	host   string

	write sync.Mutex
	mu    sync.Mutex
	calls map[uint64]context.CancelFunc
	wg    sync.WaitGroup
}

func (c *tunnelConn) shut(code int, why string) {
	_ = c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, why), time.Now().Add(writeWait))
	c.stop()
}

func (c *tunnelConn) stop() {
	c.cancel()
	time.AfterFunc(lingerWait, func() { _ = c.conn.Close() })
}

func (c *tunnelConn) read() {
	defer c.cancel()
	limit := int64(tunnelHead + tunnelHeadMax + frameRoom)
	if n := c.t.opt.Mux.ReadLimit(); n > 0 {
		c.conn.SetReadLimit(limit + int64(n))
	}
	alive := 2 * c.t.opt.KeepAlive
	extend := func(string) error { return c.conn.SetReadDeadline(time.Now().Add(alive)) }
	c.conn.SetPongHandler(extend)
	for c.ctx.Err() == nil {
		_ = extend("")
		kind, raw, err := c.conn.ReadMessage()
		if err != nil || c.ctx.Err() != nil {
			return
		}
		var head tunnelRequest
		var fk byte
		var id uint64
		var body []byte
		if kind == websocket.BinaryMessage {
			fk, id, body, err = decodeFrame(raw, &head)
		}
		switch {
		case kind != websocket.BinaryMessage || err != nil:
			c.shut(websocket.CloseUnsupportedData, "a tunnel frame is binary: kind, id, head length, JSON head, body")
			return
		case fk == kindCancel:
			c.drop(id)
		case fk == kindRequest:
			c.start(id, head, body)
		default:
			c.shut(websocket.CloseProtocolError, "a client sends only requests and cancels")
			return
		}
	}
}

func (c *tunnelConn) drop(id uint64) {
	c.mu.Lock()
	stop := c.calls[id]
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (c *tunnelConn) start(id uint64, head tunnelRequest, body []byte) {
	c.mu.Lock()
	_, dup := c.calls[id]
	busy := len(c.calls) >= c.t.opt.MaxCalls
	ctx, stop := context.WithCancel(c.ctx)
	if !dup && !busy {
		c.calls[id] = stop
	}
	c.mu.Unlock()
	switch {
	case dup:
		stop()
		c.shut(websocket.CloseProtocolError, "a call id is still in use")
		return
	case busy:
		stop()
		c.reply(id, http.StatusTooManyRequests, connect.CodeUnavailable, "this socket already runs its most calls at once")
		return
	}
	c.wg.Go(func() {
		defer c.finish(id, stop)
		w := c.serve(ctx, head, body)
		if ctx.Err() != nil {
			return
		}
		c.send(id, w)
	})
}

func (c *tunnelConn) finish(id uint64, stop context.CancelFunc) {
	c.mu.Lock()
	delete(c.calls, id)
	c.mu.Unlock()
	stop()
}

func (c *tunnelConn) serve(ctx context.Context, head tunnelRequest, body []byte) (w *recorder) {
	w = &recorder{header: http.Header{}}
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				slog.ErrorContext(ctx, "transport/ws: a tunnel call panicked", "path", head.Path, "panic", p, "stack", string(debug.Stack()))
			}
			w = &recorder{header: http.Header{}}
			w.fail(http.StatusInternalServerError, connect.CodeInternal, "the call failed")
		}
	}()
	kind, known := c.t.opt.Mux.Kind(head.Path)
	ct := head.Header.Get("Content-Type")
	switch {
	case !strings.HasPrefix(head.Path, "/"):
		w.fail(http.StatusBadRequest, connect.CodeInvalidArgument, "a call path starts with /")
		return w
	case known && kind != connect.StreamTypeUnary:
		w.fail(http.StatusBadRequest, connect.CodeUnimplemented, head.Path+" is a stream; a tunnel carries unary calls")
		return w
	case strings.HasPrefix(ct, "application/grpc") || strings.HasPrefix(ct, "application/connect+"):
		w.fail(http.StatusUnsupportedMediaType, connect.CodeUnimplemented, "a tunnel carries unary Connect calls, not "+ct)
		return w
	}
	method := head.Method
	if method == "" {
		method = http.MethodPost
	}
	target := head.Path
	if head.Query != "" {
		target += "?" + head.Query
	}
	r, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		w.fail(http.StatusBadRequest, connect.CodeInvalidArgument, err.Error())
		return w
	}
	r.Header = c.base.Clone()
	for name, values := range head.Header {
		name = http.CanonicalHeaderKey(name)
		if !c.t.settable[name] {
			w.fail(http.StatusBadRequest, connect.CodeInvalidArgument, "a call may not set "+name+": send it on the upgrade, or name it in TunnelOptions.Headers")
			return w
		}
		r.Header[name] = values
	}
	r.RemoteAddr, r.Host, r.ContentLength = c.remote, c.host, int64(len(body))
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/1.1", 1, 1
	c.t.calls.ServeHTTP(w, r)
	return w
}

func (c *tunnelConn) reply(id uint64, status int, code connect.Code, msg string) {
	w := &recorder{header: http.Header{}}
	w.fail(status, code, msg)
	c.send(id, w)
}

func (c *tunnelConn) send(id uint64, w *recorder) {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	if c.peer > 0 && w.body.Len() > c.peer {
		over := w.body.Len()
		w = &recorder{header: http.Header{}}
		w.fail(http.StatusRequestEntityTooLarge, connect.CodeResourceExhausted, fmt.Sprintf("the reply is %d bytes, over the %d this client reads", over, c.peer))
		status = w.status
	}
	raw, err := encodeFrame(kindResponse, id, tunnelResponse{Status: status, Header: w.header}, w.body.Bytes())
	if err != nil {
		w = &recorder{header: http.Header{}}
		w.fail(http.StatusInternalServerError, connect.CodeInternal, err.Error())
		if raw, err = encodeFrame(kindResponse, id, tunnelResponse{Status: w.status}, w.body.Bytes()); err != nil {
			return
		}
	}
	c.write.Lock()
	defer c.write.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if c.conn.WriteMessage(websocket.BinaryMessage, raw) != nil {
		c.stop()
	}
}

type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *recorder) Header() http.Header { return w.header }

func (w *recorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *recorder) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(b)
}

func (w *recorder) Flush() {}

func (w *recorder) fail(status int, code connect.Code, msg string) { refuse(w, status, code, msg) }

func refuse(w http.ResponseWriter, status int, code connect.Code, msg string) {
	raw, _ := json.Marshal(map[string]string{"code": code.String(), "message": msg})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
