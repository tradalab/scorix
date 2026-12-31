package ws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
)

type ClientOptions struct {
	// Header goes on the upgrade request, so every call carries it, for example Authorization.
	Header http.Header
	// KeepAlive is how often a ping goes out; a server silent for two of them is gone. Zero means 30s.
	KeepAlive time.Duration
	// ReadMaxBytes caps each reply; the server answers a larger one with CodeResourceExhausted. Zero means 4 MiB.
	ReadMaxBytes int
	// DialTimeout bounds opening the socket. Zero means 30s.
	DialTimeout time.Duration
}

// Client is a connect.HTTPClient that sends unary Connect calls through a Tunnel over one socket,
// opened on the first call and again on the next call after it drops. A refused upgrade comes back as
// a reply with its status, so 401 reads as CodeUnauthenticated. Safe for concurrent use.
type Client struct {
	url string
	opt ClientOptions

	mu      sync.Mutex
	live    *clientConn
	dialing *dialAttempt
	closed  bool
}

type dialAttempt struct {
	done    chan struct{}
	refused *refusal
	err     error
}

type refusal struct {
	status int
	header http.Header
	body   []byte
}

func refusalOf(status int, code connect.Code, msg string) *refusal {
	raw, _ := json.Marshal(map[string]string{"code": code.String(), "message": msg})
	return &refusal{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: raw}
}

func (r *refusal) response(req *http.Request) *http.Response {
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", r.status, http.StatusText(r.status)),
		StatusCode:    r.status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        r.header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(r.body)),
		ContentLength: int64(len(r.body)),
		Request:       req,
	}
}

// NewClient takes the socket URL, ws:// or wss://, or http:// or https:// for the same. Pass the
// Client as transport/connect.ConnOptions.HTTPClient with GRPC false; dial the Conn at the server's origin.
func NewClient(url string, opt ClientOptions) *Client {
	if opt.KeepAlive <= 0 {
		opt.KeepAlive = 30 * time.Second
	}
	if opt.ReadMaxBytes <= 0 {
		opt.ReadMaxBytes = 4 << 20
	}
	if opt.DialTimeout <= 0 {
		opt.DialTimeout = 30 * time.Second
	}
	if rest, ok := strings.CutPrefix(url, "http"); ok {
		url = "ws" + rest
	}
	return &Client{url: url, opt: opt}
}

// Close drops the socket; calls in flight fail and later ones are refused.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	live := c.live
	c.live = nil
	c.mu.Unlock()
	if live != nil {
		live.end(errClientClosed)
	}
	return nil
}

var errClientClosed = errors.New("transport/ws: the tunnel client is closed")

func (c *Client) Do(req *http.Request) (*http.Response, error) {
	ct := req.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/grpc") || strings.HasPrefix(ct, "application/connect+") {
		return nil, fmt.Errorf("transport/ws: a tunnel carries unary Connect calls, not %s", ct)
	}
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	conn, refused, err := c.open(req.Context())
	if err != nil {
		return nil, err
	}
	if refused != nil {
		return refused.response(req), nil
	}
	if conn.peer > 0 && len(body) > conn.peer {
		return refusalOf(http.StatusRequestEntityTooLarge, connect.CodeResourceExhausted, fmt.Sprintf("the request is %d bytes, over the %d the server reads", len(body), conn.peer)).response(req), nil
	}
	head := tunnelRequest{Method: req.Method, Path: req.URL.Path, Query: req.URL.RawQuery, Header: req.Header}
	got, err := conn.call(req.Context(), head, body)
	if errors.Is(err, errHeadTooLong) {
		return refusalOf(http.StatusRequestHeaderFieldsTooLarge, connect.CodeResourceExhausted, err.Error()).response(req), nil
	}
	if err != nil {
		return nil, err
	}
	got.Request = req
	return got, nil
}

func (c *Client) open(ctx context.Context) (*clientConn, *refusal, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, nil, errClientClosed
		}
		if c.live != nil && c.live.alive() {
			live := c.live
			c.mu.Unlock()
			return live, nil, nil
		}
		a := c.dialing
		if a == nil {
			a = &dialAttempt{done: make(chan struct{})}
			c.dialing = a
			go c.dial(a)
		}
		c.mu.Unlock()
		select {
		case <-a.done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		if a.refused != nil || a.err != nil {
			return nil, a.refused, a.err
		}
	}
}

func (c *Client) dial(a *dialAttempt) {
	defer close(a.done)
	ctx, cancel := context.WithTimeout(context.Background(), c.opt.DialTimeout)
	defer cancel()
	d := websocket.Dialer{Subprotocols: []string{TunnelSubprotocol}, HandshakeTimeout: c.opt.DialTimeout}
	header := c.opt.Header.Clone()
	if header == nil {
		header = http.Header{}
	}
	header.Set(limitHeader, strconv.Itoa(c.opt.ReadMaxBytes))
	ws, res, err := d.DialContext(ctx, c.url, header)
	var cc *clientConn
	switch {
	case err != nil && res != nil && res.StatusCode != http.StatusSwitchingProtocols:
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		_ = res.Body.Close()
		a.refused = &refusal{status: res.StatusCode, header: res.Header, body: raw}
	case err != nil:
		a.err = fmt.Errorf("transport/ws: dial %s: %w", c.url, err)
	default:
		ws.SetReadLimit(int64(tunnelHead + tunnelHeadMax + frameRoom + c.opt.ReadMaxBytes))
		life, stop := context.WithCancel(context.Background())
		cc = &clientConn{conn: ws, stop: stop, life: life, peer: readLimit(res.Header), waiting: map[uint64]chan clientReply{}}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dialing = nil
	if cc == nil {
		return
	}
	if c.closed {
		_ = ws.Close()
		a.err = errClientClosed
		return
	}
	c.live = cc
	go cc.read(2 * c.opt.KeepAlive)
	go keepPinging(cc.life, ws, c.opt.KeepAlive, func() { cc.end(errors.New("transport/ws: the server stopped answering pings")) })
}

type clientReply struct {
	res *http.Response
	err error
}

type clientConn struct {
	conn *websocket.Conn
	peer int
	life context.Context
	stop context.CancelFunc

	write   sync.Mutex
	mu      sync.Mutex
	next    uint64
	waiting map[uint64]chan clientReply
	err     error
}

func (cc *clientConn) alive() bool { return cc.life.Err() == nil }

func (cc *clientConn) end(err error) {
	cc.mu.Lock()
	if cc.err == nil {
		cc.err = err
	}
	waiting := cc.waiting
	cc.waiting = map[uint64]chan clientReply{}
	cc.mu.Unlock()
	cc.stop()
	_ = cc.conn.Close()
	for _, ch := range waiting {
		ch <- clientReply{err: err}
	}
}

func (cc *clientConn) call(ctx context.Context, head tunnelRequest, body []byte) (*http.Response, error) {
	ch := make(chan clientReply, 1)
	cc.mu.Lock()
	if cc.err != nil {
		err := cc.err
		cc.mu.Unlock()
		return nil, err
	}
	cc.next++
	id := cc.next
	cc.waiting[id] = ch
	cc.mu.Unlock()
	raw, err := encodeFrame(kindRequest, id, head, body)
	if err == nil {
		err = cc.send(raw)
	}
	if err != nil {
		cc.forget(id)
		return nil, err
	}
	select {
	case got := <-ch:
		return got.res, got.err
	case <-ctx.Done():
		if cc.forget(id) {
			if raw, err := encodeFrame(kindCancel, id, nil, nil); err == nil {
				_ = cc.send(raw)
			}
		}
		return nil, ctx.Err()
	}
}

func (cc *clientConn) forget(id uint64) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	_, ok := cc.waiting[id]
	delete(cc.waiting, id)
	return ok
}

func (cc *clientConn) send(raw []byte) error {
	cc.write.Lock()
	defer cc.write.Unlock()
	_ = cc.conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := cc.conn.WriteMessage(websocket.BinaryMessage, raw); err != nil {
		err = fmt.Errorf("transport/ws: send: %w", err)
		go cc.end(err)
		return err
	}
	return nil
}

func (cc *clientConn) read(alive time.Duration) {
	extend := func(string) error { return cc.conn.SetReadDeadline(time.Now().Add(alive)) }
	cc.conn.SetPongHandler(extend)
	for {
		_ = extend("")
		kind, raw, err := cc.conn.ReadMessage()
		if err != nil {
			cc.end(fmt.Errorf("transport/ws: the socket dropped: %w", err))
			return
		}
		var head tunnelResponse
		var fk byte
		var id uint64
		var body []byte
		if kind == websocket.BinaryMessage {
			fk, id, body, err = decodeFrame(raw, &head)
		}
		if kind != websocket.BinaryMessage || err != nil || fk != kindResponse {
			cc.end(errors.New("transport/ws: the server sent a frame that is not a tunnel reply"))
			return
		}
		cc.mu.Lock()
		ch := cc.waiting[id]
		delete(cc.waiting, id)
		cc.mu.Unlock()
		if ch == nil {
			continue
		}
		if head.Header == nil {
			head.Header = http.Header{}
		}
		ch <- clientReply{res: &http.Response{
			Status:        fmt.Sprintf("%d %s", head.Status, http.StatusText(head.Status)),
			StatusCode:    head.Status,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        head.Header,
			Body:          io.NopCloser(bytes.NewReader(body)),
			ContentLength: int64(len(body)),
		}}
	}
}
