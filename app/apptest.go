package app

import (
	"context"
	"encoding/json"
	"io"
	"sync"

	"github.com/tradalab/scorix/internal/apptest"
	"github.com/tradalab/scorix/kernel"
)

var testHooks sync.Once

// InstallTestHooks fills internal/apptest so tests outside package app, such as the auth
// module's, reach the parts of an *App with no public API. Only tests call it; a production
// binary never runs it, so the linker drops what it reaches.
func InstallTestHooks() { testHooks.Do(installTestHooks) }

func installTestHooks() {
	apptest.Invoke = func(a any, ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error) {
		return a.(*App).reg.Invoke(inProcess(ctx), name, data)
	}
	apptest.StopModules = func(a any) { a.(*App).stopModules() }
	apptest.AuthFailure = func(a any) error { return a.(*App).authFailure() }
	apptest.StartAuthz = func(a any, web bool) error { return a.(*App).startAuthz(context.Background(), web) }
	apptest.RefuseOpenWeb = func(a any, addr string) error { return a.(*App).refuseOpenWeb(addr) }
	apptest.RunCLI = func(a any, args []string, in io.Reader, out, errw io.Writer) int {
		return a.(*App).runCLI(args, cliIO{in: in, out: out, err: errw})
	}
	apptest.RuleOf = func(a any, name string) kernel.Rule { return a.(*App).ruleOf(name) }
	apptest.DeclaredPermissions = func(a any) []string { return a.(*App).declaredPermissions() }
	apptest.Names = func(a any) []string { return a.(*App).reg.Names() }
	apptest.Caller = caller
}
