//go:build darwin && !ios

package wkwebview

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/ebitengine/purego/objc"

	"github.com/tradalab/scorix/internal/mac"
	"github.com/tradalab/scorix/internal/origin"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/webview"
	"github.com/tradalab/scorix/window"
)

// view hosts one WKWebView. JS -> Go arrives through the "scorix" script
// message handler (window.webkit.messageHandlers.scorix.postMessage); Go -> JS
// is evaluateJavaScript calling the bridge's global __scorix_receive.
type view struct {
	wk objc.ID // WKWebView, owned by its window's content view
	// gone is set as the window closes. Once the window is freed v.wk is a
	// dangling pointer, and the address may already belong to a newer web view,
	// so nothing may message it after this.
	gone atomic.Bool

	mu    sync.Mutex
	onMsg func(raw []byte)

	guard    origin.Guard
	external func(url string)
}

var viewByWK sync.Map // WKWebView objc.ID -> *view

func newView(r *rt, opts window.Options) (*view, error) {
	v := &view{external: r.external}
	v.guard.Trust("")

	// Every delegate class first: one that cannot be defined fails the window
	// here, before anything native needs releasing.
	ui, err := uiDelegate()
	if err != nil {
		return nil, err
	}
	nav, err := navigationDelegate()
	if err != nil {
		return nil, err
	}
	script, err := newScriptHandler()
	if err != nil {
		return nil, err
	}

	cfg := objc.ID(cls("WKWebViewConfiguration")).Send(sel("alloc")).Send(sel("init"))
	// WKWebView copies its configuration, so ours goes once the view exists.
	defer cfg.Send(sel("release"))
	ucc := cfg.Send(sel("userContentController"))

	// The controller retains its handler strongly: drop the +1 from new.
	ucc.Send(sel("addScriptMessageHandler:name:"), script, nsString("scorix"))
	script.Send(sel("release"))

	if opts.DevTools {
		prefs := cfg.Send(sel("preferences"))
		yes := objc.ID(cls("NSNumber")).Send(sel("numberWithBool:"), true)
		prefs.Send(sel("setValue:forKey:"), yes, nsString("developerExtrasEnabled"))
	}

	// Bridge / init script, before any page script on every navigation.
	if opts.InitScript != "" {
		addUserScript(ucc, opts.InitScript)
	}

	// In-process custom schemes (scorix:// ...) - must be configured before the
	// web view is created.
	r.mu.Lock()
	schemes := make([]string, 0, len(r.schemes))
	for scheme := range r.schemes {
		schemes = append(schemes, scheme)
	}
	r.mu.Unlock()
	for _, scheme := range schemes {
		h, err := newSchemeHandler()
		if err != nil {
			return nil, err
		}
		cfg.Send(sel("setURLSchemeHandler:forURLScheme:"), h, nsString(scheme))
		h.Send(sel("release")) // the configuration keeps it
	}

	rect := nsRect{Size: nsSize{W: float64(opts.Width), H: float64(opts.Height)}}
	viewClass := cls("WKWebView")
	if opts.FileDrop {
		// A window that cannot take drops is still a window: open it without.
		if c, err := dropWebViewClass(); err != nil {
			logger.Error("wkwebview: file drop unavailable", "err", err)
		} else {
			viewClass = c
		}
	}
	wk := msgSendRectCfg(objc.ID(viewClass).Send(sel("alloc")),
		sel("initWithFrame:configuration:"), rect, cfg)
	if wk == 0 {
		return nil, fmt.Errorf("wkwebview: WKWebView init failed")
	}
	wk.Send(sel("setAutoresizingMask:"), uint64(2|16)) // NSViewWidthSizable|NSViewHeightSizable
	wk.Send(sel("setUIDelegate:"), ui)
	wk.Send(sel("setNavigationDelegate:"), nav)

	v.wk = wk
	viewByWK.Store(wk, v)
	return v, nil
}

var (
	uiDelegateOnce sync.Once
	uiDelegateObj  objc.ID
	uiDelegateErr  error
)

// uiDelegate returns the shared WKUIDelegate that auto-grants microphone
// capture for getUserMedia({audio}) (voice input). WKWebView holds UIDelegate
// weakly, so the +1 from new is parked in a package var (never released) to
// keep the object alive.
func uiDelegate() (objc.ID, error) {
	uiDelegateOnce.Do(func() {
		_, err := mac.DefineClass(
			"ScorixUIDelegate",
			cls("NSObject"),
			[]string{"WKUIDelegate"},
			[]objc.MethodDef{
				{
					Cmd: sel("webView:requestMediaCapturePermissionForOrigin:initiatedByFrame:type:decisionHandler:"),
					Fn: func(_ objc.ID, _ objc.SEL, _, _, _ objc.ID, captureType int64, handler objc.ID) {
						defer recoverCB("requestMediaCapturePermission")
						// The handler MUST run on every request or the getUserMedia
						// promise hangs; grant microphone, deny camera/combined.
						decision := wkPermissionDeny
						if captureType == wkMediaCaptureMicrophone {
							decision = wkPermissionGrant
						}
						invokeCaptureDecision(handler, decision)
					},
				},
			},
		)
		if err != nil {
			uiDelegateErr = fmt.Errorf("wkwebview: UI delegate: %w", err)
			return
		}
		uiDelegateObj = objc.ID(cls("ScorixUIDelegate")).Send(sel("new"))
	})
	return uiDelegateObj, uiDelegateErr
}

var (
	navigationDelegateOnce sync.Once
	navigationDelegateObj  objc.ID
	navigationDelegateErr  error
)

func navigationDelegate() (objc.ID, error) {
	navigationDelegateOnce.Do(func() {
		_, err := mac.DefineClass(
			"ScorixNavigationDelegate",
			cls("NSObject"),
			[]string{"WKNavigationDelegate"},
			[]objc.MethodDef{
				{
					Cmd: sel("webView:decidePolicyForNavigationAction:decisionHandler:"),
					Fn: func(_ objc.ID, _ objc.SEL, wk, action, handler objc.ID) {
						policy := wkNavigationActionPolicyAllow
						defer func() { invokeCaptureDecision(handler, policy) }()
						defer recoverCB("decidePolicyForNavigationAction")
						if v, ok := viewByWK.Load(wk); ok && v.(*view).keepsOut(action) {
							policy = wkNavigationActionPolicyCancel
						}
					},
				},
			},
		)
		if err != nil {
			navigationDelegateErr = fmt.Errorf("wkwebview: navigation delegate: %w", err)
			return
		}
		navigationDelegateObj = objc.ID(cls("ScorixNavigationDelegate")).Send(sel("new"))
	})
	return navigationDelegateObj, navigationDelegateErr
}

func (v *view) keepsOut(action objc.ID) bool {
	if frame := action.Send(sel("targetFrame")); frame != 0 && !mac.Send[bool](frame, sel("isMainFrame")) {
		return false
	}
	target := nsStringToGo(action.Send(sel("request")).Send(sel("URL")).Send(sel("absoluteString")))
	if !v.guard.KeepsOut(target) {
		return false
	}
	if v.guard.FirstRefusal(target) {
		logger.Warn("wkwebview: kept a navigation out of the window, it leaves the origin the app loaded", "origin", origin.Of(target))
	}
	if v.external != nil && mac.Send[int64](action, sel("navigationType")) == wkNavigationTypeLinkActivated {
		go v.external(target)
	}
	return true
}

func addUserScript(ucc objc.ID, js string) {
	script := msgSendScript(objc.ID(cls("WKUserScript")).Send(sel("alloc")),
		sel("initWithSource:injectionTime:forMainFrameOnly:"),
		nsString(js), wkInjectAtDocumentStart, false)
	ucc.Send(sel("addUserScript:"), script)
	script.Send(sel("release")) // the controller keeps it
}

func (v *view) Navigate(url string) {
	v.guard.Trust(url)
	dispatchMain(func() {
		if !v.open() {
			return
		}
		req := objc.ID(cls("NSURLRequest")).Send(sel("requestWithURL:"), nsURL(url))
		v.wk.Send(sel("loadRequest:"), req)
	})
}

func (v *view) LoadHTML(html string) {
	v.guard.Trust("")
	dispatchMain(func() {
		if !v.open() {
			return
		}
		v.wk.Send(sel("loadHTMLString:baseURL:"), nsString(html), objc.ID(0))
	})
}

func (v *view) InitScript(js string) {
	dispatchMain(func() {
		if !v.open() {
			return
		}
		ucc := v.wk.Send(sel("configuration")).Send(sel("userContentController"))
		addUserScript(ucc, js)
	})
}

func (v *view) Eval(js string) {
	dispatchMain(func() {
		if !v.open() {
			return
		}
		// nil completion handler - fire and forget, like the other backends.
		v.wk.Send(sel("evaluateJavaScript:completionHandler:"), nsString(js), objc.ID(0))
	})
}

func (v *view) OpenDevTools() {
	// The Web Inspector needs the developerExtrasEnabled preference and a
	// private API to open programmatically; enable-by-preference is a TODO
	// for the hardware-validation pass.
}

func (v *view) OnMessage(fn func(raw []byte)) {
	v.mu.Lock()
	v.onMsg = fn
	v.mu.Unlock()
}

// PostMessage delivers a Go -> JS envelope by evaluating
// __scorix_receive("<json>") - the raw JSON is embedded as a JS string
// literal (json-escaped), and the bridge JSON.parses it.
func (v *view) PostMessage(raw []byte) error {
	lit, err := json.Marshal(string(raw))
	if err != nil {
		return err
	}
	v.Eval("window.__scorix_receive && window.__scorix_receive(" + string(lit) + ")")
	return nil
}

var (
	scriptHandlerOnce sync.Once
	scriptHandlerErr  error
)

// newScriptHandler answers a +1 instance.
func newScriptHandler() (objc.ID, error) {
	scriptHandlerOnce.Do(func() {
		_, scriptHandlerErr = mac.DefineClass(
			"ScorixScriptHandler",
			cls("NSObject"),
			[]string{"WKScriptMessageHandler"},
			[]objc.MethodDef{
				{
					Cmd: sel("userContentController:didReceiveScriptMessage:"),
					Fn: func(self objc.ID, _ objc.SEL, _ objc.ID, message objc.ID) {
						defer recoverCB("didReceiveScriptMessage")
						if raw, v, ok := acceptScriptMessage(message); ok {
							v.mu.Lock()
							fn := v.onMsg
							v.mu.Unlock()
							if fn != nil && raw != "" {
								fn([]byte(raw))
							}
						}
					},
				},
			},
		)
	})
	if scriptHandlerErr != nil {
		return 0, fmt.Errorf("wkwebview: script handler: %w", scriptHandlerErr)
	}
	return objc.ID(cls("ScorixScriptHandler")).Send(sel("new")), nil
}

// acceptScriptMessage checks who sent a message before reading it. Any frame in
// the page can post to the handler - a cross-origin iframe included - and with
// any JS value: the frame is checked first, then the body must be a string,
// because UTF8String sent to an NSDictionary or NSNumber raises an exception
// that aborts the process.
func acceptScriptMessage(message objc.ID) (string, *view, bool) {
	vv, ok := viewByWK.Load(message.Send(sel("webView")))
	if !ok {
		return "", nil, false
	}
	v := vv.(*view)
	frame := message.Send(sel("frameInfo"))
	doc := nsStringToGo(frame.Send(sel("request")).Send(sel("URL")).Send(sel("absoluteString")))
	if frame == 0 || !isYes(frame, "isMainFrame") || !v.guard.Allows(doc) {
		if v.guard.FirstRefusal(doc) {
			logger.Warn("wkwebview: dropped IPC from a frame outside the origin the app loaded", "origin", origin.Of(doc))
		}
		return "", nil, false
	}
	body := message.Send(sel("body"))
	if !mac.IsKind(body, "NSString") {
		logger.Warn("wkwebview: dropped IPC whose body is not a string")
		return "", nil, false
	}
	return nsStringToGo(body), v, true
}

var (
	schemeHandlerOnce sync.Once
	schemeHandlerErr  error

	// Tasks being served, so a stop from WebKit is seen before an answer is
	// sent: messaging a stopped task raises.
	schemeTasks sync.Map // task objc.ID -> *schemeTask
)

type schemeTask struct{ stopped atomic.Bool }

// newSchemeHandler answers a +1 instance.
func newSchemeHandler() (objc.ID, error) {
	schemeHandlerOnce.Do(func() {
		_, schemeHandlerErr = mac.DefineClass(
			"ScorixSchemeHandler",
			cls("NSObject"),
			[]string{"WKURLSchemeHandler"},
			[]objc.MethodDef{
				{
					Cmd: sel("webView:startURLSchemeTask:"),
					Fn: func(self objc.ID, _ objc.SEL, _ objc.ID, task objc.ID) {
						defer recoverCB("startURLSchemeTask")
						startSchemeTask(task)
					},
				},
				{
					Cmd: sel("webView:stopURLSchemeTask:"),
					Fn: func(self objc.ID, _ objc.SEL, _ objc.ID, task objc.ID) {
						defer recoverCB("stopURLSchemeTask")
						if st, ok := schemeTasks.Load(task); ok {
							st.(*schemeTask).stopped.Store(true)
						}
					},
				},
			},
		)
	})
	if schemeHandlerErr != nil {
		return 0, fmt.Errorf("wkwebview: scheme handler: %w", schemeHandlerErr)
	}
	return objc.ID(cls("ScorixSchemeHandler")).Send(sel("new")), nil
}

// startSchemeTask reads the request on the main thread, serves it on a goroutine
// and answers back on the main thread. Serving inline froze the whole UI for as
// long as a handler took - a proxied dev server, a large file.
func startSchemeTask(task objc.ID) {
	r := currentRT()
	if r == nil {
		return
	}
	urlObj := task.Send(sel("request")).Send(sel("URL"))
	rawURL := nsStringToGo(urlObj.Send(sel("absoluteString")))
	scheme := nsStringToGo(urlObj.Send(sel("scheme")))
	r.mu.Lock()
	h := r.schemes[scheme]
	r.mu.Unlock()

	st := &schemeTask{}
	schemeTasks.Store(task, st)
	task.Send(sel("retain")) // until the answer is sent
	urlObj.Send(sel("retain"))
	go func() {
		mime, body := serveScheme(h, rawURL)
		dispatchMain(func() {
			defer schemeTasks.Delete(task)
			defer task.Send(sel("release"))
			defer urlObj.Send(sel("release"))
			if st.stopped.Load() {
				return
			}
			answerSchemeTask(task, urlObj, mime, body)
		})
	}()
}

func serveScheme(h webview.SchemeHandler, rawURL string) (mime string, body []byte) {
	mime, body = "text/plain", []byte("not found")
	if h == nil {
		return mime, body
	}
	defer func() {
		if r := recover(); r != nil {
			logger.Error("wkwebview: scheme handler panicked", "url", rawURL, "panic", r)
			mime, body = "text/plain", []byte("internal error")
		}
	}()
	resp := h(&webview.Request{Method: "GET", URL: rawURL})
	if resp == nil {
		return mime, body
	}
	if resp.Body != nil {
		if b, err := io.ReadAll(resp.Body); err == nil {
			body = b
		}
		if c, ok := resp.Body.(io.Closer); ok {
			_ = c.Close()
		}
	}
	// NSURLResponse carries no status; error pages still render their body.
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		mime = ct
	}
	return mime, body
}

func answerSchemeTask(task, urlObj objc.ID, mime string, body []byte) {
	// MIMEType is matched by exact string, so the charset has to travel in
	// textEncodingName; "text/html; charset=utf-8" misses "text/html" and
	// WebKit paints the page as source text.
	mediaType, charset := webview.SplitContentType(mime)
	encoding := objc.ID(0)
	if charset != "" {
		encoding = nsString(charset)
	}
	urlResp := msgSendURLResp(objc.ID(cls("NSURLResponse")).Send(sel("alloc")),
		sel("initWithURL:MIMEType:expectedContentLength:textEncodingName:"),
		urlObj, nsString(mediaType), int64(len(body)), encoding)
	task.Send(sel("didReceiveResponse:"), urlResp)
	urlResp.Send(sel("release")) // the task keeps what it needs

	task.Send(sel("didReceiveData:"), nsData(body))
	task.Send(sel("didFinish"))
}
