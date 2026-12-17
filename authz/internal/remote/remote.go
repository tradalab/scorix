// Package remote is the JSON over HTTP client the authz engine adapters share.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxBody = 8 << 20

// DefaultTimeout bounds a call when the adapter is given no HTTP client.
const DefaultTimeout = 5 * time.Second

// Client posts JSON to one engine; Name prefixes every error.
type Client struct {
	Name       string
	Base       string
	HTTP       *http.Client
	Header     http.Header
	HeaderFunc func(ctx context.Context, h http.Header)
	Token      string
}

// StatusError is an answer outside 2xx.
type StatusError struct {
	Engine string
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: the engine answered %d: %s", e.Engine, e.Status, e.Body)
}

// New checks base is an absolute http or https URL.
func New(name, base string) (Client, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Client{}, fmt.Errorf("%s: URL %q is not an absolute http or https URL", name, base)
	}
	return Client{Name: name, Base: strings.TrimSuffix(base, "/")}, nil
}

// Path joins segments onto Base, each escaped.
func (c Client) Path(segments ...string) string {
	var b strings.Builder
	b.WriteString(c.Base)
	for _, s := range segments {
		for p := range strings.SplitSeq(strings.Trim(s, "/"), "/") {
			b.WriteByte('/')
			b.WriteString(url.PathEscape(p))
		}
	}
	return b.String()
}

// Do sends in as JSON (none when nil) to target and decodes a 2xx answer into out, keeping
// JSON numbers as json.Number.
func (c Client) Do(ctx context.Context, method, target string, in any, accept string, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("%s: %w", c.Name, err)
	}
	for k, vs := range c.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.HeaderFunc != nil {
		c.HeaderFunc(ctx, req.Header)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: DefaultTimeout}
	}
	res, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", c.Name, err)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return fmt.Errorf("%s: reading the answer: %w", c.Name, err)
	}
	if len(data) > maxBody {
		return fmt.Errorf("%s: the answer is over %d bytes", c.Name, maxBody)
	}
	if res.StatusCode/100 != 2 {
		snippet := string(data)
		if len(snippet) > 512 {
			snippet = snippet[:512]
		}
		return &StatusError{Engine: c.Name, Status: res.StatusCode, Body: snippet}
	}
	if out == nil {
		return nil
	}
	if err := Decode(string(data), out); err != nil {
		return fmt.Errorf("%s: the answer is not the expected JSON: %w", c.Name, err)
	}
	return nil
}

// Decode reads the JSON in data into out, keeping numbers as json.Number.
func Decode(data string, out any) error {
	dec := json.NewDecoder(strings.NewReader(data))
	dec.UseNumber()
	return dec.Decode(out)
}

// ErrUnsupported marks a filter an adapter cannot turn into a kernel.Cond.
var ErrUnsupported = errors.New("the condition cannot be expressed as a kernel.Cond")

// Scalar is v as a filter value: a string, bool, nil, int64 or float64; anything else is
// ErrUnsupported.
func Scalar(v any) (any, error) {
	switch x := v.(type) {
	case nil, string, bool:
		return x, nil
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, nil
		}
		f, err := x.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, fmt.Errorf("%w: number %s", ErrUnsupported, x)
		}
		return f, nil
	}
	return nil, fmt.Errorf("%w: value %v is not a scalar", ErrUnsupported, v)
}

// Scalars is each of vs as Scalar.
func Scalars(vs []any) ([]any, error) {
	out := make([]any, len(vs))
	for i, v := range vs {
		s, err := Scalar(v)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}
