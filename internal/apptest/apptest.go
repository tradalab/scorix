// Package apptest reaches into an *app.App from tests outside package app, such as the auth
// module's; app.InstallTestHooks fills every hook, and a is always an *app.App.
package apptest

import (
	"context"
	"encoding/json"
	"io"

	"github.com/tradalab/scorix/kernel"
)

var (
	Invoke              func(a any, ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error)
	StopModules         func(a any)
	AuthFailure         func(a any) error
	StartAuthz          func(a any, web bool) error
	RefuseOpenWeb       func(a any, addr string) error
	RunCLI              func(a any, args []string, in io.Reader, out, errw io.Writer) int
	RuleOf              func(a any, name string) kernel.Rule
	DeclaredPermissions func(a any) []string
	Names               func(a any) []string
	Caller              func(ctx context.Context, via kernel.Via, p kernel.Principal) context.Context
)
