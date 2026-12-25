package updater

import (
	"context"
	"fmt"

	"github.com/tradalab/scorix/internal/macsig"
	"github.com/tradalab/scorix/logger"
)

// checkMacUpdateSignature decides whether the bundle about to replace the
// running app may do so, the way Sparkle does: it must be soundly signed, and
// satisfy the designated requirement of the app it replaces.
//
// The appcast signature already proved who published the archive. This proves
// the bundle inside is the same program - and keeps a signed app from ever
// being swapped for an unsigned or ad-hoc one, which would also reset every
// permission the user granted it.
func checkMacUpdateSignature(ctx context.Context, current, next string) error {
	cur, err := macsig.Describe(ctx, current)
	if err != nil {
		return fmt.Errorf("read the running app's signature: %w", err)
	}
	// A build with no seal of its own (sign.macos.mode: off, or made before
	// scorix sealed every bundle) has nothing to hold the next one to.
	if cur.Kind == macsig.Unsigned || cur.LinkerSigned {
		logger.Info("[updater] running build has no bundle signature; trusting the update on its appcast signature")
		return nil
	}
	if err := macsig.Verify(ctx, next); err != nil {
		return fmt.Errorf("the new app's signature is broken: %w", err)
	}
	nxt, err := macsig.Describe(ctx, next)
	if err != nil {
		return fmt.Errorf("read the new app's signature: %w", err)
	}
	var satisfies error = errNotChecked
	if cur.Kind == macsig.DeveloperID || cur.Kind == macsig.Certificate {
		req, err := macsig.Requirement(ctx, current)
		if err != nil {
			return fmt.Errorf("read the running app's designated requirement: %w", err)
		}
		satisfies = macsig.Satisfies(ctx, next, req)
	}
	note, err := trustMacUpdate(cur, nxt, satisfies)
	if err != nil {
		return err
	}
	if note != "" {
		logger.Info("[updater] " + note)
	}
	return nil
}

var errNotChecked = fmt.Errorf("not checked")

// trustMacUpdate is the decision, apart from the tools. satisfies is the result
// of checking next against the current app's designated requirement.
func trustMacUpdate(cur, next macsig.Info, satisfies error) (note string, err error) {
	if next.Kind == macsig.Unsigned || next.LinkerSigned {
		return "", fmt.Errorf("the new app carries no signature over its bundle")
	}
	switch cur.Kind {
	case macsig.Unsigned, macsig.Adhoc:
		// An ad-hoc requirement is the exact cdhash, which no other build can
		// meet. The appcast signature is all there is to go on.
		return fmt.Sprintf("running build is %s signed; trusting the update on its appcast signature (now %s)", cur.Kind, next.Kind), nil
	}
	if satisfies == nil {
		return "", nil
	}
	// The one way out of a certificate: up to a Developer ID for the same
	// bundle, as an app moves from a self-signed beta to a notarized release.
	if cur.Kind == macsig.Certificate && next.Kind == macsig.DeveloperID && cur.Identifier != "" && cur.Identifier == next.Identifier {
		return fmt.Sprintf("signing identity moves to Developer ID team %s", next.TeamID), nil
	}
	return "", fmt.Errorf("the new app is not signed by the same identity as the running one (%s %s, new %s %s): %w",
		cur.Kind, firstAuthority(cur), next.Kind, firstAuthority(next), satisfies)
}

func firstAuthority(i macsig.Info) string {
	if len(i.Authorities) > 0 {
		return fmt.Sprintf("%q", i.Authorities[0])
	}
	return "-"
}
