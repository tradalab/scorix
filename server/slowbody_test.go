package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/tradalab/scorix/kernel"
	scorixconnect "github.com/tradalab/scorix/transport/connect"
	"github.com/tradalab/scorix/transport/mcp"
	"github.com/tradalab/scorix/transport/rest"
)

func clientOf(t *testing.T, h2 bool) *http.Client {
	t.Helper()
	var p http.Protocols
	p.SetHTTP1(!h2)
	p.SetUnencryptedHTTP2(h2)
	tr := &http.Transport{Protocols: &p}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func onBoth(t *testing.T, fn func(t *testing.T, c *http.Client)) {
	for name, h2 := range map[string]bool{"http/1.1": false, "h2c": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fn(t, clientOf(t, h2))
		})
	}
}

func readAll(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), rest.Status(err))
		return
	}
	fmt.Fprint(w, len(raw))
}

func drip(t *testing.T, first string, every time.Duration) io.Reader {
	t.Helper()
	pr, pw := io.Pipe()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); pr.Close() })
	go func() {
		if _, err := io.WriteString(pw, first); err != nil {
			return
		}
		for {
			select {
			case <-stop:
				return
			case <-time.After(every):
				if _, err := io.WriteString(pw, " "); err != nil {
					return
				}
			}
		}
	}()
	return pr
}

func TestAClientThatStopsSendingItsBodyGivesUpItsPlace(t *testing.T) {
	t.Parallel()
	onBoth(t, func(t *testing.T, c *http.Client) {
		s := New(Options{MaxInFlight: 1, BodyStall: 200 * time.Millisecond})
		s.Mount("/upload", http.HandlerFunc(readAll))
		base := runServer(t, s)
		go func() {
			if res, err := c.Post(base+"/upload", "text/plain", drip(t, "x", time.Hour)); err == nil {
				res.Body.Close()
			}
		}()
		time.Sleep(100 * time.Millisecond)
		deadline := time.Now().Add(3 * time.Second)
		for {
			res, err := http.Post(base+"/upload", "text/plain", strings.NewReader("abc"))
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("another caller still gets %d", res.StatusCode)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func TestAStalledBodyIsAnswered408(t *testing.T) {
	t.Parallel()
	onBoth(t, func(t *testing.T, c *http.Client) {
		s := New(Options{BodyStall: 200 * time.Millisecond})
		s.Mount("/upload", http.HandlerFunc(readAll))
		res, err := c.Post(runServer(t, s)+"/upload", "text/plain", drip(t, "x", time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusRequestTimeout {
			t.Fatalf("status = %d, want 408", res.StatusCode)
		}
	})
}

func TestASlowUploadThatKeepsMovingFinishes(t *testing.T) {
	t.Parallel()
	onBoth(t, func(t *testing.T, c *http.Client) {
		s := New(Options{BodyStall: 300 * time.Millisecond})
		s.Mount("/upload", http.HandlerFunc(readAll))
		pr, pw := io.Pipe()
		go func() {
			for range 12 {
				io.WriteString(pw, "x")
				time.Sleep(75 * time.Millisecond)
			}
			pw.Close()
		}()
		res, err := c.Post(runServer(t, s)+"/upload", "text/plain", pr)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if raw, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusOK || string(raw) != "12" {
			t.Fatalf("%d %q", res.StatusCode, raw)
		}
	})
}

func TestAHandlerOutlivesTheBodyDeadlineBeforeBetweenAndAfterReads(t *testing.T) {
	t.Parallel()
	onBoth(t, func(t *testing.T, c *http.Client) {
		s := New(Options{BodyStall: 150 * time.Millisecond})
		s.Mount("/work", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, n := range []int{1, 2} {
				time.Sleep(400 * time.Millisecond)
				if _, err := io.ReadFull(r.Body, make([]byte, n)); err != nil {
					http.Error(w, err.Error(), http.StatusTeapot)
					return
				}
			}
			if rest, err := io.ReadAll(r.Body); err != nil || len(rest) != 1<<20-3 {
				http.Error(w, fmt.Sprint(len(rest), err), http.StatusTeapot)
				return
			}
			select {
			case <-r.Context().Done():
				http.Error(w, "cancelled", http.StatusTeapot)
			case <-time.After(400 * time.Millisecond):
				fmt.Fprint(w, "done")
			}
		}))
		base := runServer(t, s)
		for range 2 {
			res, err := c.Post(base+"/work", "text/plain", strings.NewReader(strings.Repeat("x", 1<<20)))
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if string(raw) != "done" {
				t.Fatalf("%d %s", res.StatusCode, raw)
			}
		}
	})
}

func TestAConnectionRefusedBeforeItsBodyArrivesIsClosed(t *testing.T) {
	t.Parallel()
	s := New(Options{BodyStall: 200 * time.Millisecond})
	s.Mount("/refused", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	conn := dialed(t, runServer(t, s))
	fmt.Fprint(conn, "POST /refused HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\n1")
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	raw, err := io.ReadAll(conn)
	if err != nil || !strings.HasPrefix(string(raw), "HTTP/1.1 401") {
		t.Fatalf("%q, %v", raw, err)
	}
}

func dialed(t *testing.T, base string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestAnIdleConnectionIsClosed(t *testing.T) {
	t.Parallel()
	conn := dialed(t, runServer(t, New(Options{IdleTimeout: 200 * time.Millisecond})))
	fmt.Fprint(conn, "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n")
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	raw, err := io.ReadAll(conn)
	if err != nil || !strings.HasPrefix(string(raw), "HTTP/1.1 204") {
		t.Fatalf("%q, %v", raw, err)
	}
}

func rpcs(t *testing.T, opt Options, rule kernel.Rule) string {
	t.Helper()
	s := New(opt)
	c, err := scorixconnect.NewMux(scorixconnect.Options{Auth: anyone, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	scorixconnect.Unary(c, echo, rule, upper)
	scorixconnect.ServerStream(c, "/test.Echo/Many", rule, func(_ context.Context, in *wrapperspb.StringValue, send func(*wrapperspb.StringValue) error) error {
		return send(in)
	})
	scorixconnect.BidiStream(c, "/test.Echo/Chat", kernel.Rule{}, func(_ context.Context, recv func() (*wrapperspb.StringValue, error), send func(*wrapperspb.StringValue) error) error {
		for {
			in, err := recv()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := send(in); err != nil {
				return err
			}
		}
	})
	s.Mount("/test.Echo/", c)
	r, err := rest.NewMux(rest.Options{Auth: anyone, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	rest.Handle(r, rest.Route{Method: "POST", Path: "/api/echo", Procedure: echo, Body: "*", Rule: rule}, upper)
	s.Mount("/api/", r)
	m, err := mcp.NewMux(mcp.Options{Auth: anyone, Timeout: 300 * time.Millisecond, Audit: func(context.Context, mcp.Event) {}})
	if err != nil {
		t.Fatal(err)
	}
	s.Mount("/mcp", m)
	return runServer(t, s)
}

func TestABodyFedByDripsEndsWithTheTimeoutOfItsRPC(t *testing.T) {
	t.Parallel()
	envelope := "\x00\x00\x00\x00\x10"
	for name, call := range map[string]struct{ path, contentType, first string }{
		"rest":                  {"/api/echo", "application/json", " "},
		"mcp":                   {"/mcp", "application/json", " "},
		"connect unary":         {echo, "application/json", " "},
		"grpc unary":            {echo, "application/grpc", envelope},
		"connect server stream": {"/test.Echo/Many", "application/connect+json", envelope},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			onBoth(t, func(t *testing.T, c *http.Client) {
				if name == "grpc unary" && c.Transport.(*http.Transport).Protocols.HTTP1() {
					t.Skip("gRPC needs HTTP/2")
				}
				base := rpcs(t, Options{BodyStall: 5 * time.Second}, kernel.Rule{Timeout: 300 * time.Millisecond})
				req, _ := http.NewRequest(http.MethodPost, base+call.path, drip(t, call.first, 60*time.Millisecond))
				req.Header.Set("Content-Type", call.contentType)
				req.Header.Set("Connect-Protocol-Version", "1")
				start := time.Now()
				res, err := c.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if took := time.Since(start); took > 700*time.Millisecond || took < 250*time.Millisecond {
					t.Errorf("answered after %v: %d %s", took, res.StatusCode, raw)
				}
				switch name {
				case "rest", "mcp":
					if res.StatusCode != http.StatusRequestTimeout {
						t.Errorf("status = %d %s, want 408", res.StatusCode, raw)
					}
				case "grpc unary":
					if got := res.Header.Get("Grpc-Status") + res.Trailer.Get("Grpc-Status"); got != "4" {
						t.Errorf("grpc-status = %q, want 4", got)
					}
				default:
					if !strings.Contains(string(raw), "deadline_exceeded") {
						t.Errorf("%d %s", res.StatusCode, raw)
					}
				}
			})
		})
	}
}

func TestABidiStreamMayStaySilentPastTheBodyDeadline(t *testing.T) {
	t.Parallel()
	base := rpcs(t, Options{BodyStall: 150 * time.Millisecond, IdleTimeout: 150 * time.Millisecond}, kernel.Rule{})
	for name, opts := range map[string][]connect.ClientOption{"connect": nil, "grpc": {connect.WithGRPC()}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st := connect.NewClient[wrapperspb.StringValue, wrapperspb.StringValue](clientOf(t, true), base+"/test.Echo/Chat", opts...).CallBidiStream(context.Background())
			for range 2 {
				if err := st.Send(wrapperspb.String("x")); err != nil {
					t.Fatal(err)
				}
				if _, err := st.Receive(); err != nil {
					t.Fatal(err)
				}
				time.Sleep(500 * time.Millisecond)
			}
			_ = st.CloseRequest()
			_ = st.CloseResponse()
		})
	}
}
