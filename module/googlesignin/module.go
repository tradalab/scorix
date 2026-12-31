// Package googlesignin signs a person in with the Google account sheet of Android's Credential
// Manager and returns Google's ID token for the app's server to verify. Other platforms report
// unavailable.
package googlesignin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/logger"
	"github.com/tradalab/scorix/module"
	"github.com/tradalab/scorix/native"
)

// Fault codes of SignIn besides fault's canceled, unavailable and invalid.
const (
	CodeNoCredential = "no_credential"
	CodeFailed       = "failed"
)

type Config struct {
	Enabled bool `json:"enabled"`
}

type Module struct {
	cfg Config
}

func New() *Module { return &Module{} }

func (m *Module) Name() string       { return "googlesignin" }
func (m *Module) Version() string    { return "1.0.0" }
func (m *Module) Capability() string { return "googlesignin" }

func (m *Module) OnLoad(ctx *module.Context) error {
	logger.Info(fmt.Sprintf("[googlesignin] loading (v%s)", m.Version()))
	if err := ctx.Decode(&m.cfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}
	module.Expose(m, "SignIn", ctx.IPC, module.AtDevice())
	module.Expose(m, "SignOut", ctx.IPC, module.AtDevice())
	return nil
}

// Request names the Google web client the ID token is minted for and the nonce it must carry.
// Auto asks quietly: only an account chosen before, with no sheet when there is none.
type Request struct {
	ServerClientID string `json:"serverClientId"`
	Nonce          string `json:"nonce"`
	Auto           bool   `json:"auto,omitempty"`
}

// Credential is what Google says; the server must verify IDToken before trusting any of it.
type Credential struct {
	IDToken     string `json:"idToken"`
	Email       string `json:"email"`
	DisplayName string `json:"displayName,omitempty"`
}

func (m *Module) SignIn(ctx context.Context, req Request) (*Credential, error) {
	return SignIn(ctx, req)
}

func (m *Module) SignOut(ctx context.Context, _ struct{}) error {
	return SignOut(ctx)
}

// SignIn shows Google's account sheet, or with Auto picks a known account without one. Fault
// codes: canceled, no_credential, unavailable, invalid, failed.
func SignIn(ctx context.Context, req Request) (*Credential, error) {
	if strings.TrimSpace(req.ServerClientID) == "" || strings.TrimSpace(req.Nonce) == "" {
		return nil, fault.New(fault.CodeInvalid, "a Google sign-in needs the server client id and a nonce")
	}
	c, err := hostapi.GoogleSignIn.SignIn(ctx, &hostapi.GoogleSignInRequest{ServerClientId: req.ServerClientID, Nonce: req.Nonce, Auto: req.Auto})
	if err != nil {
		return nil, mapErr(err)
	}
	return &Credential{IDToken: c.IdToken, Email: c.Email, DisplayName: c.DisplayName}, nil
}

// SignOut forgets the account chosen, so the next Auto sign-in shows nothing and picks no one.
func SignOut(ctx context.Context) error {
	if _, err := hostapi.GoogleSignIn.SignOut(ctx, &hostapi.Empty{}); err != nil {
		return mapErr(err)
	}
	return nil
}

func mapErr(err error) error {
	if errors.Is(err, native.ErrUnavailable) {
		return fault.New(fault.CodeUnavailable, "Google sign-in is not available on this platform")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fault.Wrap(fault.CodeCanceled, err)
	}
	var ne *native.Error
	if errors.As(err, &ne) {
		if ne.Code == "no_plugin" {
			return fault.New(fault.CodeUnavailable, "this app has no Google sign-in plugin: only an Android build with the googlesignin module on carries one")
		}
		return fault.New(ne.Code, ne.Message)
	}
	return err
}
