package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/internal/apptest"
	"github.com/tradalab/scorix/kernel"
)

func newApp(o app.Options) (*appAuth, error) { return newAppWith(o, Options{}) }

func newAppWith(o app.Options, ao Options) (*appAuth, error) {
	m := New(ao)
	o.Auth = m
	if _, err := app.New(o); err != nil {
		return nil, err
	}
	return m.a, nil
}

func (a *appAuth) invoke(ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
	return apptest.Invoke(a.App, ctx, name, data)
}

func (a *appAuth) stopModules() { apptest.StopModules(a.App) }

func (a *appAuth) authFailure() error { return apptest.AuthFailure(a.App) }

func (a *appAuth) startAuthz(web bool) error { return apptest.StartAuthz(a.App, web) }

func (a *appAuth) refuseOpenWeb(addr string) error { return apptest.RefuseOpenWeb(a.App, addr) }

func (a *appAuth) ruleOf(name string) kernel.Rule { return apptest.RuleOf(a.App, name) }

func (a *appAuth) declaredPermissions() []string { return apptest.DeclaredPermissions(a.App) }

type cliIO struct {
	in       io.Reader
	out, err io.Writer
}

func (a *appAuth) runCLI(args []string, cio cliIO) int {
	return apptest.RunCLI(a.App, args, cio.in, cio.out, cio.err)
}

func caller(ctx context.Context, via kernel.Via, p kernel.Principal) context.Context {
	return apptest.Caller(ctx, via, p)
}

func remote(id string) context.Context {
	return caller(context.Background(), kernel.ViaWebSocket, kernel.Principal{Kind: kernel.User, ID: id})
}

func fromWindow() context.Context {
	return caller(context.Background(), kernel.ViaIPC, app.LocalPrincipal())
}

func isNoPolicy(err error) bool {
	return err != nil && strings.Contains(err.Error(), "nothing decides permissions")
}

func runCLIWith(o app.Options, args []string, setup func(*appAuth) error, cio cliIO) int {
	a, err := newApp(o)
	if err != nil {
		_, _ = fmt.Fprintln(cio.err, "error:", err)
		return app.ExitError
	}
	if err := setup(a); err != nil {
		_, _ = fmt.Fprintln(cio.err, "error:", err)
		return app.ExitError
	}
	return a.runCLI(args, cio)
}
