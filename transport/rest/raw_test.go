package rest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/server"
)

func rawMux(t *testing.T, opt Options, r Route, fn func(http.ResponseWriter, *http.Request) error) *Mux {
	t.Helper()
	if opt.Auth == nil {
		opt.Auth = anyone
	}
	if opt.Timeout == 0 {
		opt.Timeout = 5 * time.Second
	}
	m, err := NewMux(opt)
	if err != nil {
		t.Fatal(err)
	}
	Raw(m, r, fn)
	return m
}

func send(t *testing.T, h http.Handler, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/firmware/d1", body))
	return w
}

func TestEveryGateRefusesARawRouteBeforeItsHandler(t *testing.T) {
	nobody := kernel.AuthenticatorFunc(func(context.Context, kernel.Call) (context.Context, error) {
		return nil, fault.New(fault.CodeUnauthenticated, "who")
	})
	deny := kernel.PolicyFunc(func(context.Context, kernel.Principal, string) error { return fault.New(fault.CodeDenied, "no") })
	rate := func(per kernel.RatePer) kernel.Rule {
		return kernel.Rule{Rates: []kernel.Rate{{Calls: 1, Window: time.Hour, Per: per}}}
	}
	for name, c := range map[string]struct {
		opt    Options
		rule   kernel.Rule
		body   io.Reader
		before int
		want   int
	}{
		"nobody":              {Options{Auth: nobody}, kernel.Rule{}, nil, 0, 401},
		"no permission":       {Options{Policy: deny}, kernel.Rule{Permission: "firmware.push"}, nil, 0, 403},
		"rate of the caller":  {Options{Limiter: kernel.NewMemoryLimiter()}, rate(kernel.PerCaller), nil, 1, 429},
		"rate of the address": {Options{Limiter: kernel.NewMemoryLimiter()}, rate(kernel.PerAddress), nil, 1, 429},
		"declared too long":   {Options{MaxBody: 4}, kernel.Rule{}, strings.NewReader("12345"), 0, 413},
	} {
		t.Run(name, func(t *testing.T) {
			ran := 0
			var audits []kernel.Audit
			c.rule.Audit = true
			c.opt.Audit = func(_ context.Context, a kernel.Audit) { audits = append(audits, a) }
			m := rawMux(t, c.opt, Route{Method: "POST", Path: "/firmware/{device}", Rule: c.rule}, func(http.ResponseWriter, *http.Request) error { ran++; return nil })
			for range c.before {
				send(t, m, nil)
			}
			w := send(t, m, c.body)
			if w.Code != c.want || ran != c.before {
				t.Errorf("%d %s, want %d; the handler ran %d times", w.Code, w.Body, c.want, ran)
			}
			if last := audits[len(audits)-1]; last.Err == nil || last.Procedure != "/raw/POST /firmware/{device}" {
				t.Errorf("the refusal was audited as %+v", last)
			}
		})
	}
}

func TestARawRouteHoldsAPlaceWhileItRuns(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	m := rawMux(t, Options{}, Route{Method: "POST", Path: "/firmware/{device}", Rule: kernel.Rule{Caps: []kernel.Cap{{Calls: 1, Per: kernel.PerAll}}}}, func(http.ResponseWriter, *http.Request) error {
		close(entered)
		<-release
		return nil
	})
	first := make(chan int)
	go func() { first <- send(t, m, nil).Code }()
	<-entered
	if w := send(t, m, nil); w.Code != 429 {
		t.Errorf("a second at once = %d", w.Code)
	}
	close(release)
	if code := <-first; code != 200 {
		t.Errorf("the first = %d", code)
	}
}

func TestARawHandlerSeesItsCallerPathAndDeadlineAndIsAuditedAndObserved(t *testing.T) {
	var audit kernel.Audit
	var seen []string
	opt := Options{
		Audit:    func(_ context.Context, a kernel.Audit) { audit = a },
		Observer: observerFunc(func(transport string, c kernel.Call, err error) { seen = append(seen, transport+" "+c.Procedure) }),
	}
	m := rawMux(t, opt, Route{Method: "POST", Path: "/firmware/{device}", Procedure: "/iot.Firmware/Push", Rule: kernel.Rule{Audit: true, Timeout: time.Minute}}, func(w http.ResponseWriter, r *http.Request) error {
		p, _ := kernel.PrincipalFrom(r.Context())
		by, _ := r.Context().Deadline()
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "blob" || r.PathValue("device") != "d1" || p.Kind == "" || time.Until(by) < 50*time.Second {
			t.Errorf("body %q %v, device %q, caller %v, deadline in %v", body, err, r.PathValue("device"), p, time.Until(by))
		}
		w.WriteHeader(http.StatusAccepted)
		return nil
	})
	if w := send(t, m, strings.NewReader("blob")); w.Code != http.StatusAccepted {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if audit.Procedure != "/iot.Firmware/Push" || audit.RequestJSON() != `{"device":"d1"}` || audit.Err != nil {
		t.Errorf("audit %+v %s", audit, audit.RequestJSON())
	}
	if strings.Join(seen, ",") != "rest /iot.Firmware/Push" {
		t.Errorf("observed %v", seen)
	}
}

func TestThePolicyOfARawRouteReadsItsPathValues(t *testing.T) {
	own := kernel.PolicyFunc(func(ctx context.Context, _ kernel.Principal, _ string) error {
		req, _ := kernel.RequestFrom(ctx)
		if _, ok := req.Field("other"); ok {
			t.Error("a name the path does not have was found")
		}
		if device, ok := req.Field("device"); !ok || device != "d1" {
			return fault.New(fault.CodeDenied, "not your device")
		}
		return nil
	})
	m := rawMux(t, Options{Policy: own}, Route{Method: "POST", Path: "/firmware/{device}", Rule: kernel.Rule{Permission: "firmware.push"}}, func(http.ResponseWriter, *http.Request) error { return nil })
	if w := send(t, m, nil); w.Code != 200 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

type observerFunc func(transport string, c kernel.Call, err error)

func (f observerFunc) Start(ctx context.Context, transport string, c kernel.Call) (context.Context, func(error)) {
	return ctx, func(err error) { f(transport, c, err) }
}

func TestAnErrorOfARawHandlerIsWrittenOnlyWhenNothingWas(t *testing.T) {
	log := &bytes.Buffer{}
	var audited error
	opt := Options{MaxBody: 4, Audit: func(_ context.Context, a kernel.Audit) { audited = a.Err }}
	for name, c := range map[string]struct {
		fn     func(http.ResponseWriter, *http.Request) error
		status int
		body   string
		logged bool
	}{
		"before a reply": {func(http.ResponseWriter, *http.Request) error { return fault.New(fault.CodeNotFound, "no such device") }, 404, `"message":"no such device"`, false},
		"its own reply": {func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, "<busy/>")
			return errors.New("busy")
		}, 409, "<busy/>", true},
		"after an early hint": {func(w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusEarlyHints)
			return fault.New(fault.CodeNotFound, "gone")
		}, 404, "gone", false},
		"a body that runs past the cap": {func(_ http.ResponseWriter, r *http.Request) error {
			b, err := io.ReadAll(r.Body)
			if string(b) != "1234" {
				t.Errorf("read %q", b)
			}
			return err
		}, 413, `"code":"resource_exhausted"`, false},
	} {
		t.Run(name, func(t *testing.T) {
			log.Reset()
			m := rawMux(t, opt, Route{Method: "POST", Path: "/firmware/{device}", Rule: kernel.Rule{Audit: true}}, c.fn)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				m.ServeHTTP(w, r.WithContext(observe.WithLogger(r.Context(), slog.New(slog.NewTextHandler(log, nil)))))
			}))
			res, err := http.Post(srv.URL+"/firmware/d1", "application/octet-stream", io.MultiReader(strings.NewReader("12345")))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			srv.Close()
			if res.StatusCode != c.status || !strings.Contains(string(body), c.body) || (c.logged && string(body) != c.body) {
				t.Errorf("%d %s, want %d %s", res.StatusCode, body, c.status, c.body)
			}
			if audited == nil || (log.Len() > 0) != c.logged {
				t.Errorf("audited %v, log %q", audited, log)
			}
		})
	}
}

func TestARawRouteThatAsksForWhatNeedsAMessagePanicsAtRegistration(t *testing.T) {
	for name, r := range map[string]Route{
		"replay":        {Rule: kernel.Rule{Replay: true}},
		"resource":      {Rule: kernel.Rule{Resource: kernel.ResourceRef{Type: "device", Field: "id"}}},
		"resource list": {Rule: kernel.Rule{ResourceList: "device"}},
		"body":          {Body: "*"},
		"headers":       {Headers: map[string]string{"a": "A"}},
		"audit":         {Rule: kernel.Rule{Audit: true}},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("registered in silence")
				}
			}()
			r.Method, r.Path = "POST", "/x"
			rawMux(t, Options{}, r, func(http.ResponseWriter, *http.Request) error { return nil })
		})
	}
}

func TestTheRouteCapWinsOverTheMuxCapAndBelowZeroIsNone(t *testing.T) {
	big := strings.Repeat("x", 5<<20)
	for name, c := range map[string]struct {
		mux, route int64
		body       string
		want       int
	}{
		"default":        {0, 0, big, 413},
		"mux raises it":  {8 << 20, 0, big, 200},
		"route raises":   {0, 8 << 20, big, 200},
		"route lowers":   {8 << 20, 3, "1234", 413},
		"exactly at cap": {0, 4, "1234", 200},
		"none":           {-1, 0, big, 200},
	} {
		m := rawMux(t, Options{MaxBody: c.mux}, Route{Method: "POST", Path: "/firmware/{device}", MaxBody: c.route}, func(_ http.ResponseWriter, r *http.Request) error {
			_, err := io.Copy(io.Discard, r.Body)
			return err
		})
		for _, body := range []io.Reader{strings.NewReader(c.body), io.MultiReader(strings.NewReader(c.body))} {
			if w := send(t, m, body); w.Code != c.want {
				t.Errorf("%s: %d, want %d", name, w.Code, c.want)
			}
		}
	}
}

func TestTheTemporaryFilesOfAMultipartUploadAreRemoved(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, dir)
	}
	parse := func(_ http.ResponseWriter, r *http.Request) error {
		if err := r.ParseMultipartForm(1); err != nil {
			return err
		}
		if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) == 0 {
			return errors.New("the upload never reached the disk, so this proves nothing")
		}
		return nil
	}
	m := rawMux(t, Options{MaxBody: 64 << 20, Timeout: time.Minute}, Route{Method: "POST", Path: "/raw"}, parse)
	base := listen(t, m, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := parse(w, r); err != nil {
			http.Error(w, err.Error(), 500)
		}
	}))
	for _, path := range []string{"/raw", "/plain", "/probe"} {
		var form bytes.Buffer
		mw := multipart.NewWriter(&form)
		part, _ := mw.CreateFormFile("file", "a.bin")
		_, _ = part.Write(make([]byte, 12<<20))
		_ = mw.Close()
		res, err := http.Post(base+path, mw.FormDataContentType(), &form)
		if err != nil {
			t.Fatal(err)
		}
		why, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, why)
		}
		left := []os.DirEntry{nil}
		for by := time.Now().Add(2 * time.Second); len(left) > 0 && time.Now().Before(by); time.Sleep(5 * time.Millisecond) {
			left, _ = os.ReadDir(dir)
		}
		if len(left) > 0 {
			t.Errorf("%s left %d temporary files", path, len(left))
		}
	}
}

func listen(t *testing.T, m *Mux, plain http.Handler) string {
	t.Helper()
	s := server.New(server.Options{})
	s.Mount("/raw", m)
	s.Mount("/plain", plain)
	s.Probe("/probe", plain)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })
	return "http://" + ln.Addr().String()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestA200MiBUploadIsStreamedNotHeldInMemory(t *testing.T) {
	const size = 200 << 20
	m := rawMux(t, Options{Timeout: time.Minute}, Route{Method: "POST", Path: "/raw", MaxBody: size}, func(_ http.ResponseWriter, r *http.Request) error {
		n, err := io.Copy(io.Discard, r.Body)
		if n != size {
			t.Errorf("read %d bytes, %v", n, err)
		}
		return err
	})
	base := listen(t, m, http.NotFoundHandler())
	for _, h2 := range []bool{false, true} {
		var p http.Protocols
		p.SetHTTP1(!h2)
		p.SetUnencryptedHTTP2(h2)
		tr := &http.Transport{Protocols: &p}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		res, err := (&http.Client{Transport: tr}).Post(base+"/raw", "application/octet-stream", io.LimitReader(zeros{}, size))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		runtime.ReadMemStats(&after)
		tr.CloseIdleConnections()
		if got := after.TotalAlloc - before.TotalAlloc; res.StatusCode != 200 || got >= size {
			t.Errorf("h2 %v: %d, %d MiB allocated for a %d MiB upload", h2, res.StatusCode, got>>20, size>>20)
		}
	}
}
