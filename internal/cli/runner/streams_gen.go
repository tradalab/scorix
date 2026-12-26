package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tradalab/scorix/idl"
	"github.com/tradalab/scorix/internal/cli/template"
)

type GenerateStreamsOptions struct {
	JSONOut io.Writer
	Proto   string
	Out     string
	Check   bool
}

type streamsTemplateData struct {
	Messages []streamMessage
	Services []streamService
}

type streamMessage struct {
	Name   string
	Fields []streamField
}

type streamField struct{ Name, Type string }

type streamService struct {
	Name    string
	Streams []streamRPC
}

type streamRPC struct{ Name, Arity, Procedure, Request, Response string }

var streamsOwnNames = []string{
	"StreamOptions", "CallOptions", "StreamError", "ServerStream", "ClientStream", "BidiStream", "Frame", "StreamCall",
	"AbortSignal", "Array", "AsyncIterable", "AsyncIterator", "IteratorResult", "Promise", "Record", "WebSocket",
}

func GenerateStreams(ctx context.Context, opt GenerateStreamsOptions) error {
	res := &GenerateResult{Check: opt.Check, Regen: "scorix generate streams"}
	err := generateStreams(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "generate streams", res, err)
	}
	return err
}

func generateStreams(ctx context.Context, opt GenerateStreamsOptions, res *GenerateResult) error {
	if opt.Proto == "" || opt.Out == "" {
		return errors.New("generate streams needs --proto and --out")
	}
	pf, err := serviceProto(opt.Proto, "generate streams")
	if err != nil {
		return err
	}
	data, err := streamsOf(pf)
	if err != nil {
		return err
	}
	source, err := template.ReadFile(template.WebStreams)
	if err != nil {
		return err
	}
	out, err := filepath.Abs(opt.Out)
	if err != nil {
		return err
	}
	return emitGenerated(ctx, filepath.Dir(out), opt.Check, res, []generatedFile{{
		Path: out, Template: source, Data: data, Force: true,
	}})
}

func streamsOf(pf idl.File) (streamsTemplateData, error) {
	var data streamsTemplateData
	byName := map[string]idl.Message{}
	for _, m := range pf.Messages {
		byName[m.Name] = m
	}
	used := map[string]bool{}
	var use func(name string)
	use = func(name string) {
		if used[name] {
			return
		}
		used[name] = true
		for _, f := range byName[name].Fields {
			if _, scalar := scalarSchema(f.Type); !scalar && f.Enum == nil {
				use(f.Type)
			}
		}
	}
	for _, svc := range pf.Services {
		s := streamService{Name: svc.Name}
		for _, rpc := range svc.RPCs {
			if rpc.Arity == "unary" {
				continue
			}
			use(rpc.RequestType)
			use(rpc.ResponseType)
			s.Streams = append(s.Streams, streamRPC{
				Name: rpc.Name, Arity: rpc.Arity, Procedure: "/" + pf.ProtoPackage + "." + svc.Name + "/" + rpc.Name,
				Request: rpc.RequestType, Response: rpc.ResponseType,
			})
		}
		if len(s.Streams) > 0 {
			data.Services = append(data.Services, s)
		}
	}
	if len(data.Services) == 0 {
		return data, fmt.Errorf("proto: package %s has no streaming rpc, so there is no client to generate; drop the command, or delete its old output", pf.ProtoPackage)
	}
	for _, m := range pf.Messages {
		if !used[m.Name] {
			continue
		}
		if slices.Contains(streamsOwnNames, m.Name) {
			return data, fmt.Errorf("proto: message %s has the name of a type the generated client uses; rename it", m.Name)
		}
		msg := streamMessage{Name: m.Name}
		for _, f := range m.Fields {
			msg.Fields = append(msg.Fields, streamField{Name: propertyTS(f.WireName), Type: wireTS(f)})
		}
		data.Messages = append(data.Messages, msg)
	}
	return data, nil
}

var identifierTS = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

func propertyTS(name string) string {
	if identifierTS.MatchString(name) {
		return name
	}
	return strconv.Quote(name)
}

func wireTS(f idl.Field) string {
	elem := wireElemTS(f)
	switch {
	case f.Map:
		return "Record<string, " + elem + ">"
	case f.Repeated && strings.Contains(elem, "|"):
		return "(" + elem + ")[]"
	case f.Repeated:
		return elem + "[]"
	}
	return elem
}

func wireElemTS(f idl.Field) string {
	if f.Enum != nil {
		names := make([]string, len(f.Enum))
		for i, v := range f.Enum {
			names[i] = strconv.Quote(v)
		}
		return strings.Join(append(names, "number"), " | ")
	}
	switch f.Type {
	case "string", "bytes", "int64", "sint64", "sfixed64", "uint64", "fixed64":
		return "string"
	case "bool":
		return "boolean"
	case "double", "float", "int32", "sint32", "sfixed32", "uint32", "fixed32":
		return "number"
	}
	return f.Type
}
