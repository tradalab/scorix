// Package backend names where web sign-in keeps its state, as auth.Options.Store wires it.
// It sits above both identity and authz, so identity itself never depends on authz.
package backend

import (
	"context"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/secrets"
)

// Backend is where web sign-in keeps its state. A nil Sessions keeps sessions in memory; a nil
// Accounts keeps no users, so SCORIX_WEB_LOCAL cannot run on it.
type Backend struct {
	Sessions identity.SessionStore
	Accounts identity.AccountStore
	Stores   identity.Stores
	// Passkeys checks WebAuthn ceremonies for the relying party rpID named name, served from origins.
	Passkeys func(rpID, name string, origins []string) (identity.WebAuthn, error)
	// Authz decides on the stored role bindings, teams and grants; extra adds roles a user holds
	// beside its bindings, such as from the caller's IdP groups, and may be nil.
	Authz func(roles []authz.Role, extra RoleSource) (authz.Engine, authz.SubjectFunc, error)
	// Jobs runs each background job once per period across replicas; Bus tells replicas to drop
	// cached stamps and decisions. Either may be nil for a single process.
	Jobs identity.JobClaimer
	Bus  identity.BusOpener
	// Rekey re-seals every value the store seals, opened with from and sealed with to, in one
	// transaction, and counts them; nil when the store seals nothing.
	Rekey func(ctx context.Context, from, to *secrets.Store) (int, error)
	// Release lets go of what the Opener took, such as the lock the admin command line checks.
	Release func()
	// Shared says other processes may serve the same store, such as replicas on one Postgres;
	// serving then refuses a Backend missing Stores.Serial, Stores.Pending, Jobs, Bus or an
	// Accounts that is an identity.ThrottleHolder.
	Shared bool
}

// OpenOptions is what the app tells an Opener. Service names the app's keychain entry, which
// seals secrets when SCORIX_MASTER_KEY is unset. Serve is false on the admin command line.
type OpenOptions struct {
	Service string
	Serve   bool
}

// Opener opens a Backend once the app's modules have started. With Serve false it fails
// while an app on this machine serves the same store.
type Opener func(ctx context.Context, o OpenOptions) (Backend, error)

// RoleSource is the roles user holds beside its role bindings, read from the call in ctx.
type RoleSource func(ctx context.Context, user string) []string
