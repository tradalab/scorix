package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/auth/identity/backend"
	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/secrets"
)

const (
	rotateMasterKeyVerb = "rotate-master-key"
	masterKeyEnv        = "SCORIX_MASTER_KEY"
	rotateUsage         = `  rotate-master-key        re-seal every second factor secret, id_token and pending sign-in step
                           from SCORIX_MASTER_KEY to a new key read from stdin, in one transaction;
                           stop every replica first, it refuses while one runs on Postgres`
)

var (
	errRotateNeedsEnvKey = errors.New("rotate-master-key needs the current key in " + masterKeyEnv + "; a key held in the OS keychain cannot be rotated here")
	errSameKey           = errors.New("the new key is the current key")
	errNoRekey           = errors.New("auth.Options.Store seals nothing it could re-seal")
)

func (a *appAuth) rotateMasterKey(ctx context.Context, args []string, cio app.AdminIO) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintln(cio.Err, adminUsage)
		return app.ExitUsage
	}
	n, recorded, err := a.rekey(ctx, cio)
	if !recorded {
		a.host.Audit(ctx, kernel.Audit{Transport: string(kernel.ViaCLI), Procedure: "admin:" + rotateMasterKeyVerb, Principal: app.LocalPrincipal(), Err: err})
	}
	switch {
	case errors.Is(err, errRotateNeedsEnvKey), errors.Is(err, errSameKey):
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitUsage
	case errors.Is(err, errNoRekey), errors.Is(err, errNoIdentity):
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitUnavailable
	case err != nil:
		_, _ = fmt.Fprintln(cio.Err, "error:", err)
		return app.ExitError
	}
	_, _ = fmt.Fprintf(cio.Out, "re-sealed %d values under the new key; set %s to it before the app starts again.\n"+
		"Values the app seals itself, such as saved connection passwords, are not touched: rotate them with the app's own tool.\n", n, masterKeyEnv)
	return app.ExitOK
}

func (a *appAuth) rekey(ctx context.Context, cio app.AdminIO) (n int, recorded bool, err error) {
	old := os.Getenv(masterKeyEnv)
	if old == "" {
		return 0, false, errRotateNeedsEnvKey
	}
	from, err := sealWith(old)
	if err != nil {
		return 0, false, fmt.Errorf("%s: %w", masterKeyEnv, err)
	}
	fresh, err := cio.Secret("New master key (base64 of 32 bytes)")
	if err != nil {
		return 0, false, fmt.Errorf("the new key: %w", err)
	}
	if strings.TrimSpace(fresh) == strings.TrimSpace(old) {
		return 0, false, errSameKey
	}
	to, err := sealWith(fresh)
	if err != nil {
		return 0, false, fmt.Errorf("the new key: %w", err)
	}
	open := a.opts.Store
	if open == nil {
		return 0, false, errNoIdentity
	}
	stop, err := cio.Start()
	if err != nil {
		return 0, false, err
	}
	defer stop()
	b, err := open(ctx, backend.OpenOptions{Service: a.host.Service})
	if err != nil {
		return 0, false, err
	}
	if b.Release != nil {
		defer b.Release()
	}
	if b.Rekey == nil {
		return 0, false, errNoRekey
	}
	start := time.Now()
	n, err = b.Rekey(ctx, from, to)
	a.recordAdmin(ctx, b, rotateMasterKeyVerb, adminTarget{}, time.Since(start), err)
	return n, true, err
}

func sealWith(key string) (*secrets.Store, error) {
	raw, err := secrets.DecodeKey(strings.TrimSpace(key))
	if err != nil {
		return nil, err
	}
	return secrets.NewWithKey(raw)
}
