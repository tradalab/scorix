package httpfetch

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/scope"
)

const (
	maxBodyBytes   = 10 << 20
	maxTimeout     = 60 * time.Second
	defaultTimeout = 15 * time.Second
)

type Config struct {
	Allow []string `json:"allow"`
}

type HTTPModule struct {
	cfg    Config
	hosts  scope.Hosts
	client *http.Client
	lookup func(string) (module.Module, bool)
}

type authorizer interface {
	Transport(base http.RoundTripper) http.RoundTripper
}

func New() *HTTPModule { return &HTTPModule{} }

func (m *HTTPModule) Name() string    { return "http" }
func (m *HTTPModule) Version() string { return "1.0.0" }

func (m *HTTPModule) Capability() string { return "http" }

func (m *HTTPModule) OnLoad(ctx *module.Context) error {
	if err := ctx.Decode(&m.cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	m.hosts = scope.NewHosts("modules.http.allow", m.cfg.Allow)
	logger.Info("[http] " + m.hosts.String())
	m.client = &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error { // an allowed host 302ing elsewhere must not become a hole
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if !m.hosts.Allows(req.URL.Host) {
				return fault.Errorf(fault.CodeDenied, "redirect to %q is outside modules.http.allow", req.URL.Host)
			}
			return nil
		},
	}
	m.lookup = ctx.Lookup
	module.Expose(m, "Fetch", ctx.IPC, module.AtDevice())
	return nil
}

type FetchRequest struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"` // default GET
	Headers   map[string]string `json:"headers"`
	Body      string            `json:"body"` // sent as-is (text)
	TimeoutMs int               `json:"timeoutMs"`
}

type FetchResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Base64  bool              `json:"base64"`
}

func (m *HTTPModule) Fetch(ctx context.Context, req FetchRequest) (*FetchResponse, error) {
	if req.URL == "" {
		return nil, fault.New("invalid_request", "url is empty")
	}
	if !strings.HasPrefix(strings.ToLower(req.URL), "http://") && !strings.HasPrefix(strings.ToLower(req.URL), "https://") {
		return nil, fault.New("invalid_request", "only http(s) URLs are allowed")
	}
	method := strings.ToUpper(req.Method)
	if method == "" {
		method = http.MethodGet
	}

	timeout := defaultTimeout
	if req.TimeoutMs > 0 {
		timeout = min(time.Duration(req.TimeoutMs)*time.Millisecond, maxTimeout)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if req.Body != "" {
		body = strings.NewReader(req.Body)
	}
	hr, err := http.NewRequestWithContext(ctx, method, req.URL, body)
	if err != nil {
		return nil, fault.Wrap("invalid_request", err)
	}
	if !m.hosts.Allows(hr.URL.Host) {
		return nil, m.hosts.Deny(hr.URL.Host)
	}
	for k, v := range req.Headers {
		hr.Header.Set(k, v)
	}

	resp, err := m.httpClient().Do(hr)
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fault.Wrap(fault.CodeUnavailable, err)
	}
	if len(data) > maxBodyBytes {
		return nil, fault.Errorf("overloaded", "response body exceeds %d bytes", maxBodyBytes)
	}

	out := &FetchResponse{Status: resp.StatusCode, Headers: map[string]string{}}
	for k := range resp.Header {
		out.Headers[k] = resp.Header.Get(k)
	}
	ct := resp.Header.Get("Content-Type")
	if isTextual(ct) {
		out.Body = string(data)
	} else {
		out.Body = base64.StdEncoding.EncodeToString(data)
		out.Base64 = true
	}
	return out, nil
}

func (m *HTTPModule) httpClient() *http.Client {
	if m.lookup == nil {
		return m.client
	}
	mod, ok := m.lookup("account")
	a, isAuth := mod.(authorizer)
	if !ok || !isAuth {
		return m.client
	}
	base := m.client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	c := *m.client
	c.Transport = a.Transport(base)
	return &c
}

func isTextual(contentType string) bool {
	ct := strings.ToLower(contentType)
	return strings.HasPrefix(ct, "text/") ||
		strings.Contains(ct, "json") ||
		strings.Contains(ct, "xml") ||
		strings.Contains(ct, "javascript") ||
		strings.Contains(ct, "x-www-form-urlencoded")
}
