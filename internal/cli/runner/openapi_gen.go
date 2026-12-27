package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tradalab/scorix/idl"
)

type GenerateOpenAPIOptions struct {
	JSONOut io.Writer
	Proto   string
	Out     string
	Title   string
	Version string
	Check   bool
}

func GenerateOpenAPI(ctx context.Context, opt GenerateOpenAPIOptions) error {
	res := &GenerateResult{Check: opt.Check, Regen: "scorix generate openapi"}
	err := generateOpenAPI(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "generate openapi", res, err)
	}
	return err
}

func generateOpenAPI(ctx context.Context, opt GenerateOpenAPIOptions, res *GenerateResult) error {
	if opt.Proto == "" || opt.Out == "" {
		return fmt.Errorf("generate openapi needs --proto and --out")
	}
	src, err := os.ReadFile(opt.Proto)
	if err != nil {
		return fmt.Errorf("read proto: %w", err)
	}
	pf, err := idl.Parse(filepath.Base(opt.Proto), string(src))
	if err != nil {
		return err
	}
	body, err := json.MarshalIndent(openAPI(pf, opt.Title, opt.Version), "", "  ")
	if err != nil {
		return err
	}
	out, err := filepath.Abs(opt.Out)
	if err != nil {
		return err
	}
	return emitGenerated(ctx, filepath.Dir(out), opt.Check, res, []generatedFile{{
		Path:     out,
		Template: "{{ . }}\n",
		Data:     string(body),
		Force:    true,
	}})
}

func openAPI(pf idl.File, title, version string) map[string]any {
	if title == "" {
		title = pf.ProtoPackage
	}
	if version == "" {
		version = "0"
	}
	byName := map[string]idl.Message{}
	for _, m := range pf.Messages {
		byName[m.Name] = m
	}
	used := map[string]bool{}
	var ref func(name string) map[string]any
	ref = func(name string) map[string]any {
		if !used[name] {
			used[name] = true
			for _, f := range byName[name].Fields {
				if _, ok := scalarSchema(f.Type); !ok && f.Enum == nil {
					ref(f.Type)
				}
			}
		}
		return map[string]any{"$ref": "#/components/schemas/" + name}
	}
	elemOf := func(f idl.Field) map[string]any {
		s, ok := fieldElem(f)
		if !ok {
			s = ref(f.Type)
		}
		return s
	}
	paramOf := func(f idl.Field) map[string]any {
		f.Optional = false
		return ruledType(f, elemOf(f))
	}
	received := pf.Received()
	typeOf := func(message string, f idl.Field) map[string]any {
		if received[message] {
			return ruledType(f, elemOf(f))
		}
		return orNull(f, shaped(f, elemOf(f)))
	}
	paths := map[string]map[string]any{}
	fromPath := map[string]bool{}
	anyAuth := false
	for _, svc := range pf.Services {
		for _, rpc := range svc.RPCs {
			h := rpc.HTTP
			if h == nil {
				continue
			}
			req := byName[rpc.RequestType]
			inPath := map[string]bool{}
			for _, p := range h.Params {
				inPath[p] = true
				fromPath[rpc.RequestType+"."+p] = true
			}
			var params []map[string]any
			for _, f := range req.Fields {
				switch {
				case inPath[f.Name]:
					params = append(params, map[string]any{"name": f.Name, "in": "path", "required": true, "schema": paramOf(f)})
				case f.Header != "":
					params = append(params, requiredParam(f, map[string]any{"name": f.Header, "in": "header", "schema": paramOf(f)}))
				case h.Body == "" && !f.Map:
					params = append(params, requiredParam(f, map[string]any{"name": f.WireName, "in": "query", "schema": paramOf(f)}))
				}
			}
			responses := map[string]any{
				"200":     map[string]any{"description": "OK", "content": map[string]any{"application/json": map[string]any{"schema": ref(rpc.ResponseType)}}},
				"default": map[string]any{"description": "The call failed or was refused"},
			}
			if len(rpc.Rates)+len(rpc.Caps) > 0 {
				responses["429"] = map[string]any{"description": "Too many calls; try again after Retry-After seconds", "headers": map[string]any{"Retry-After": map[string]any{"schema": map[string]any{"type": "integer"}}}}
			}
			op := map[string]any{
				"operationId": svc.Name + "_" + rpc.Name,
				"tags":        []string{svc.Name},
				"responses":   responses,
			}
			if rpc.Doc != "" {
				op["description"] = rpc.Doc
			}
			if len(params) > 0 {
				op["parameters"] = params
			}
			if h.Body == "*" {
				op["requestBody"] = map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": ref(rpc.RequestType)}}}
			}
			if h.Anonymous {
				op["security"] = []any{}
			} else {
				anyAuth = true
			}
			path := strings.TrimSuffix(h.Path, "{$}")
			if paths[path] == nil {
				paths[path] = map[string]any{}
			}
			paths[path][strings.ToLower(h.Method)] = op
		}
	}
	schemas := map[string]any{}
	for name := range used {
		props := map[string]any{}
		var required []string
		for _, f := range byName[name].Fields {
			props[f.WireName] = writeOnly(f, typeOf(name, f))
			if received[name] && f.MustBeSent() && f.Header == "" && !fromPath[name+"."+f.Name] {
				required = append(required, f.WireName)
			}
		}
		schemas[name] = map[string]any{"type": "object", "properties": props}
		if required != nil {
			schemas[name].(map[string]any)["required"] = required
		}
	}
	doc := map[string]any{
		"openapi": "3.1.0",
		"info":    map[string]any{"title": title, "version": version},
		"paths":   paths,
		"components": map[string]any{
			"schemas": schemas,
		},
	}
	if anyAuth {
		doc["components"].(map[string]any)["securitySchemes"] = map[string]any{"bearer": map[string]any{"type": "http", "scheme": "bearer"}}
		doc["security"] = []any{map[string]any{"bearer": []any{}}}
	}
	return doc
}
