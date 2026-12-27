package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tradalab/scorix/idl"
)

type SurfaceOptions struct {
	Dir     string
	Proto   string
	JSONOut io.Writer // non-nil switches the result to one JSON document on this writer
}

type SurfaceResult struct {
	Proto   string      `json:"proto"`
	Surface *IPCSurface `json:"surface"`
}

// Read-only twin of `generate proto`: same parse, same enrichment, no writes and
// no drift verdict. An agent asking what the frontend may call should not have to
// run a command whose name says it edits files.
func Surface(_ context.Context, opt SurfaceOptions) error {
	res := &SurfaceResult{}
	err := surfaceOf(opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "surface", res, err)
	}
	if err != nil {
		return err
	}
	printSurface(res)
	return nil
}

func surfaceOf(opt SurfaceOptions, res *SurfaceResult) error {
	if opt.Proto == "" {
		opt.Proto = DefaultProtoPath
	}
	if opt.Dir == "" {
		opt.Dir = "."
	}
	root, err := filepath.Abs(opt.Dir)
	if err != nil {
		return err
	}
	cfg, err := loadOptionalProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		return err
	}
	protoPath := resolveProtoPath(root, opt.Proto, cfg)

	pf, err := readProto(protoPath)
	if err != nil {
		return err
	}
	if _, _, err := enrichProto(&pf); err != nil {
		return err
	}
	if rel, relErr := filepath.Rel(root, protoPath); relErr == nil {
		protoPath = filepath.ToSlash(rel)
	}
	res.Proto, res.Surface = protoPath, ipcSurfaceOf(pf)
	return nil
}

func printSurface(res *SurfaceResult) {
	fmt.Printf("==> IPC surface from %s\n", res.Proto)
	for _, svc := range res.Surface.Services {
		fmt.Printf("  %s (%s)\n", svc.Name, svc.Wire)
		for _, c := range svc.Commands {
			fmt.Printf("    %-32s %s -> %s  %s\n", c.Command, c.Request, c.Reply, c.Arity)
		}
		for _, e := range svc.Events {
			fmt.Printf("    %-32s %s  event %s\n", e.Topic, e.Payload, e.Direction)
		}
	}
}

// Flag default yields to the manifest's proto: key; an explicit --proto wins. A
// missing or unreadable manifest keeps the default.
func resolveProtoPath(root, flag string, cfg *ProjectConfig) string {
	p := flag
	if p == DefaultProtoPath && cfg != nil && cfg.Proto != "" {
		p = cfg.Proto
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	return p
}

func readProto(path string) (protoFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return protoFile{}, fmt.Errorf("read proto: %w", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return protoFile{}, fmt.Errorf("proto file is empty: %s", path)
	}
	pf, err := parseProto(string(data))
	if err != nil {
		return protoFile{}, err
	}
	if len(pf.Services) == 0 {
		return protoFile{}, fmt.Errorf("no service found in proto: %s", path)
	}
	return pf, nil
}

// The names every generated artifact and the surface agree on are assigned here,
// not by the parser: call this before reading CommandName, EventName or the TS
// types off an rpc.
func enrichProto(pf *protoFile) (outEvents, inEvents []protoRPC, err error) {
	toolOf := map[string]string{}
	for i := range pf.Services {
		svc := &pf.Services[i]
		svc.Package = idl.LowerCamel(svc.Name)
		svcExported := idl.ExportedName(svc.Name)
		commands := svc.RPCs[:0]
		for j := range svc.RPCs {
			rpc := svc.RPCs[j]
			if svc.Native {
				if err := checkNative(svc, rpc); err != nil {
					return nil, nil, err
				}
				rpc.NativeMethod = idl.LowerCamel(rpc.Name)
			}
			// A stream keyword on a one-way event would be silently discarded.
			if rpc.IsEvent && rpc.Arity != "unary" {
				return nil, nil, fmt.Errorf("rpc %s.%s is @event/@broadcast and cannot also be a %s; drop the stream keyword or the annotation", svc.Name, rpc.Name, rpc.Arity)
			}
			if !rpc.IsEvent && (rpc.Arity == "client-stream" || rpc.Arity == "bidi") {
				return nil, nil, fmt.Errorf("rpc %s.%s uses the %s arity; codegen emits only unary and server-stream - wire %s by hand with app.RegisterDuplex", svc.Name, rpc.Name, rpc.Arity, rpc.Name)
			}
			// Dropping the opt-in silently is how an app ends up believing a tool is exposed.
			if rpc.MCP && rpc.IsEvent {
				return nil, nil, fmt.Errorf("rpc %s.%s is both @mcp and @event/@broadcast; a domain tool is a request with a reply and an event is neither, so drop one", svc.Name, rpc.Name)
			}
			if rpc.MCP && rpc.Arity != "unary" {
				return nil, nil, fmt.Errorf("rpc %s.%s is @mcp with the %s arity; an MCP tool call answers once, so only a unary rpc can be exposed", svc.Name, rpc.Name, rpc.Arity)
			}
			if rpc.CLI {
				if err := checkCLI(*pf, svc.Name, rpc); err != nil {
					return nil, nil, err
				}
				if rpc.CLISchema, err = mcpSchema(*pf, rpc.RequestType, flagSchema); err != nil {
					return nil, nil, err
				}
				cliJSONNames(*pf, &rpc)
			}
			rpc.LogicName = idl.ExportedName(rpc.Name) + "Logic"
			rpc.MethodName = idl.ExportedName(rpc.Name)
			rpc.FileName = idl.SnakeName(rpc.Name) + "_logic.go"
			rpc.CommandName = svc.Package + ":" + idl.KebabName(rpc.Name)
			rpc.RequestGoType = typeRef(rpc.RequestType)
			rpc.ResultGoType = typeRef(rpc.ResponseType)
			rpc.RequestTSType = tsTypeRef(rpc.RequestType)
			rpc.ResultTSType = tsTypeRef(rpc.ResponseType)
			if rpc.MCP {
				if rpc.Doc == "" {
					return nil, nil, fmt.Errorf("rpc %s.%s is @mcp with no description; a model decides whether to call a tool from its description alone, so write a comment above the rpc", svc.Name, rpc.Name)
				}
				rpc.MCPToolName = strings.ReplaceAll(rpc.CommandName, ":", "_")
				if !mcpToolNameRe.MatchString(rpc.MCPToolName) {
					return nil, nil, fmt.Errorf("rpc %s.%s would be the MCP tool %q; tool names are 1-64 of [A-Za-z0-9_-]", svc.Name, rpc.Name, rpc.MCPToolName)
				}
				if prev, taken := toolOf[rpc.MCPToolName]; taken {
					return nil, nil, fmt.Errorf("rpc %s.%s and command %s both become the MCP tool %q; rename one", svc.Name, rpc.Name, prev, rpc.MCPToolName)
				}
				toolOf[rpc.MCPToolName] = rpc.CommandName
				if rpc.MCPSchema, err = mcpSchema(*pf, rpc.RequestType, requestSchema); err != nil {
					return nil, nil, err
				}
				if rpc.MCPOutputSchema, err = mcpSchema(*pf, rpc.ResponseType, replySchema); err != nil {
					return nil, nil, err
				}
			}
			if len(rpc.Middlewares) == 0 {
				rpc.Middlewares = svc.Middlewares
			}
			// Middleware can't wrap a server-stream Sink handler; emitting one anyway
			// would silently drop an auth gate, so fail closed.
			if rpc.IsServerStream && len(rpc.Middlewares) > 0 {
				return nil, nil, fmt.Errorf("rpc %s.%s is a server-stream with @middleware %v; middleware is not supported on streaming handlers yet - remove it, or split the auth check into the handler body", svc.Name, rpc.Name, rpc.Middlewares)
			}
			if rpc.IsEvent {
				// Service-prefix the identifier so rpc names need only be unique
				// within their service (e.g. Message in both monitor and pubsub).
				rpc.EventName = rpc.CommandName
				rpc.EventGoName = rpc.MethodName
				if !strings.HasPrefix(rpc.EventGoName, svcExported) {
					rpc.EventGoName = svcExported + rpc.EventGoName
				}
				svc.Events = append(svc.Events, rpc)
				if rpc.EventDir == "in" {
					inEvents = append(inEvents, rpc)
				} else {
					outEvents = append(outEvents, rpc)
				}
				continue
			}
			commands = append(commands, rpc)
		}
		svc.RPCs = commands
	}
	// Split last, so a native service went through the same naming as any other.
	services := pf.Services[:0]
	for _, svc := range pf.Services {
		if svc.Native {
			pf.Natives = append(pf.Natives, svc)
			if !svc.NativeExpose {
				continue
			}
		}
		services = append(services, svc)
	}
	pf.Services = services
	return outEvents, inEvents, nil
}

// A plugin call is one JSON request and one reply, and the Kotlin base reserves a few names.
func checkNative(svc *protoService, rpc protoRPC) error {
	switch {
	case rpc.IsEvent:
		return fmt.Errorf("rpc %s.%s is @event in a @native service; a plugin answers calls and cannot push yet", svc.Name, rpc.Name)
	case rpc.Arity != "unary":
		return fmt.Errorf("rpc %s.%s is a %s in a @native service; a plugin call answers once", svc.Name, rpc.Name, rpc.Arity)
	case rpc.MCP || rpc.CLI:
		return fmt.Errorf("rpc %s.%s is @mcp or @cli in a @native service; expose a Go service that calls the plugin instead", svc.Name, rpc.Name)
	case len(rpc.Middlewares) > 0 || len(svc.Middlewares) > 0:
		return fmt.Errorf("service %s is @native with @middleware; its exposed commands go straight to the plugin, so check in a Go service instead", svc.Name)
	}
	switch idl.LowerCamel(rpc.Name) {
	case "call", "name", "onStart", "onStop":
		return fmt.Errorf("rpc %s.%s would hide ScorixPlugin.%s in the Kotlin base; rename it", svc.Name, rpc.Name, idl.LowerCamel(rpc.Name))
	}
	return nil
}

// Call after enrichProto: CommandName, EventName and the TS types are assigned
// there, not by the parser, so earlier is a surface of blanks.
func ipcSurfaceOf(pf protoFile) *IPCSurface {
	s := &IPCSurface{Package: pf.Package}
	for _, svc := range pf.Services {
		out := IPCService{Name: svc.Name, Wire: svc.Package}
		for _, rpc := range svc.RPCs {
			out.Commands = append(out.Commands, IPCCommand{
				Command:        rpc.CommandName,
				Request:        rpc.RequestTSType,
				Reply:          rpc.ResultTSType,
				Arity:          rpc.Arity,
				Middleware:     rpc.Middlewares,
				MCP:            rpc.MCP,
				MCPDestructive: rpc.MCPDestructive,
				CLI:            rpc.CLI,
				CLIDestructive: rpc.CLIDestructive,
				CLIHeadless:    rpc.CLIHeadless,
				CLIExec:        rpc.CLIExec,
				CLIArg:         rpc.CLIArg,
				CLIRest:        rpc.CLIRest,
				CLISecret:      rpc.CLISecret,
			})
		}
		for _, ev := range svc.Events {
			// An in event travels JS -> Go, so the pair mirrors: Go subscribes, frontend emits.
			goHelper, feHelper := "events.Emit"+ev.EventGoName, "events.on"+ev.EventGoName
			if ev.EventDir == "in" {
				goHelper, feHelper = "events.On"+ev.EventGoName, "events.emit"+ev.EventGoName
			}
			out.Events = append(out.Events, IPCEvent{
				Topic:     ev.EventName,
				Direction: ev.EventDir,
				Payload:   ev.RequestTSType,
				Go:        goHelper,
				Frontend:  feHelper,
			})
		}
		s.Services = append(s.Services, out)
	}
	return s
}
