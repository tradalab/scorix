// Code scaffolded by scorix. Safe to edit.

package main

import (
	"embed"
	"errors"
	"flag"
	"io/fs"
	"log"
{{- if .HasCLI }}
	"os"
{{- end }}

	"{{ .Module }}/internal/handler"
	"{{ .Module }}/internal/svc"
	"github.com/tradalab/scorix/app"
)

//go:embed all:.scorix/dist
var embeddedPublic embed.FS

// scorix.yaml is the single config source: app.New reads the runtime manifest
// sections (app/window/security/modules); CLI build-recipe keys are ignored.
//
//go:embed scorix.yaml
var manifest []byte

func main() {
	log.SetFlags(log.Ltime)
	options := app.Options{
		URL:      "scorix://app/index.html",
		Manifest: manifest,
	}
{{- if .HasCLI }}
	if app.IsCLI(os.Args[1:], handler.CLIWords) {
		os.Exit(app.RunCLI(manifest, os.Args[1:], setup, options))
	}
{{- end }}
	mode := flag.String("mode", "app", "run mode: app | web")
	addr := flag.String("addr", "", "web listen address override (default: manifest web.host:port / SCORIX_WEB_*)")
	mcp := flag.Bool("mcp", false, "relay MCP over stdin/stdout to the running app, starting it if needed (what an MCP client launches)")
	flag.Parse()

	// Before app.New: stdout is the protocol stream from its first byte.
	if *mcp {
		if err := app.RunMCPProxy(manifest); err != nil {
			log.Fatal(err)
		}
		return
	}

	a, err := app.New(options)
	if err != nil {
		log.Fatal(err)
	}
	if err := setup(a); err != nil {
		log.Fatal(err)
	}

	if *mode == "web" {
		listen := *addr
		if listen == "" {
			listen = a.WebAddr()
		}
		log.Printf("serving on http://%s", listen)
		if err := a.RunWeb(listen); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := a.Run(); err != nil {
		// The running instance was activated; exiting cleanly is the point.
		if errors.Is(err, app.ErrAlreadyRunning) {
			return
		}
		log.Fatal(err)
	}
}

// setup is shared with app.RunCLI once the app has @cli rpcs.
func setup(a *app.App) error {
	site, err := fs.Sub(embeddedPublic, ".scorix/dist")
	if err != nil {
		return err
	}
	a.Serve("scorix", site) // in-process assets via scorix:// (no localhost)

	sc := svc.NewServiceContext(a)
	handler.RegisterHandlers(a, sc)
	return nil
}
