package rest

import (
	"context"
	"errors"
	"net/http"
	"regexp"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/tradalab/scorix/internal/slowbody"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/observe"
	"github.com/tradalab/scorix/transport/internal/gate"
)

var pathName = regexp.MustCompile(`\{([^{}.$]+)(?:\.\.\.)?\}`)

// Raw serves fn, for an upload or an API someone else designed, behind the gates of Handle. Its body is streamed;
// Policy and Audit see the path values as the request. An error fn returns before it replies goes to WriteError, a
// later one to the log. It panics when r declares what needs a message: Body, Headers, Replay or a resource.
func Raw(m *Mux, r Route, fn func(w http.ResponseWriter, r *http.Request) error) {
	name := r.Method + " " + r.Path
	switch {
	case r.Rule.Replay:
		panic("transport/rest: " + name + " is raw, so its reply is not kept to replay an Idempotency-Key")
	case r.Rule.Resource != (kernel.ResourceRef{}) || r.Rule.ResourceList != "" || r.Rule.HideDenied:
		panic("transport/rest: " + name + " is raw, so it has no message to find a resource in; check it in the handler")
	case r.Body != "" || len(r.Headers) > 0:
		panic("transport/rest: " + name + " is raw, so its handler reads the body and headers itself")
	}
	if r.Procedure == "" {
		r.Procedure = "/raw/" + name
	}
	params := pathName.FindAllStringSubmatch(r.Path, -1)
	m.serve(r, func(hr *http.Request, r Route) (proto.Message, kernel.Fields, error) {
		path := &structpb.Struct{Fields: map[string]*structpb.Value{}}
		for _, p := range params {
			path.Fields[p[1]] = structpb.NewStringValue(hr.PathValue(p[1]))
		}
		return path, pathFields{path}, gate.Cap(hr, r.MaxBody)
	}, func(ctx context.Context, w http.ResponseWriter, hr *http.Request, _ proto.Message) (bool, error) {
		out := &reply{ResponseWriter: w}
		hr = hr.WithContext(ctx)
		defer func() {
			if hr.MultipartForm != nil {
				_ = hr.MultipartForm.RemoveAll()
			}
		}()
		err := fn(out, hr)
		if _, big := errors.AsType[gate.TooLarge](err); big || errors.Is(err, slowbody.Err) {
			err = unread(err)
		}
		if err != nil && out.begun {
			observe.Log(ctx).Warn("transport/rest: a raw handler failed after its reply began", "procedure", r.Procedure, "err", err.Error())
		}
		return out.begun, err
	})
}

type pathFields struct{ path *structpb.Struct }

func (f pathFields) Field(name string) (string, bool) {
	v, ok := f.path.Fields[name]
	return v.GetStringValue(), ok
}

type reply struct {
	http.ResponseWriter
	begun bool
}

func (r *reply) WriteHeader(status int) {
	r.begun = r.begun || status >= http.StatusOK || status == http.StatusSwitchingProtocols
	r.ResponseWriter.WriteHeader(status)
}

func (r *reply) Write(b []byte) (int, error) {
	r.begun = true
	return r.ResponseWriter.Write(b)
}

func (r *reply) Flush() {
	r.begun = true
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *reply) Unwrap() http.ResponseWriter { return r.ResponseWriter }
