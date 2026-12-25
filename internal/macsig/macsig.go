// Package macsig reads and checks macOS code signatures through codesign. The
// packager uses it to prove a bundle it signed is sound before shipping it, and
// the updater to prove an update carries the same identity as the running app.
//
// Parsing is pure and runs anywhere; the helpers that call codesign need macOS.
package macsig

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Kind is who vouches for a signature.
type Kind string

const (
	// Unsigned: no signature at all.
	Unsigned Kind = "unsigned"
	// Adhoc: a signature with no certificate - "codesign --sign -", or the one
	// the Go linker writes into every darwin/arm64 binary. It proves the bytes,
	// not who made them, so its designated requirement is just the cdhash.
	Adhoc Kind = "adhoc"
	// DeveloperID: issued by Apple to a team; the only kind Gatekeeper accepts
	// once notarized.
	DeveloperID Kind = "developer-id"
	// Certificate: any other certificate - a self-signed one, Apple Development.
	// Stable across builds, so permissions and keychain items survive updates,
	// but Gatekeeper still asks before the first launch.
	Certificate Kind = "certificate"
)

// Info is what `codesign -dvv` says about a signature.
type Info struct {
	Kind         Kind
	Identifier   string
	TeamID       string   // empty when "not set"
	Authorities  []string // leaf first
	LinkerSigned bool     // the Go linker's signature: covers the executable only
	InfoPlist    bool     // Info.plist is bound to the signature
	Sealed       bool     // the bundle's resources are sealed
}

// Parse reads the output of `codesign -d --verbose=2` (stderr and stdout).
func Parse(out []byte) Info {
	info := Info{Kind: Certificate, InfoPlist: true, Sealed: true}
	if bytes.Contains(out, []byte("code object is not signed at all")) {
		return Info{Kind: Unsigned}
	}
	adhoc := false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "Identifier":
			info.Identifier = val
		case "TeamIdentifier":
			if val != "not set" {
				info.TeamID = val
			}
		case "Authority":
			info.Authorities = append(info.Authorities, val)
		case "Signature":
			if val == "adhoc" {
				adhoc = true
			}
		case "Info.plist":
			if val == "not bound" {
				info.InfoPlist = false
			}
		case "Sealed Resources":
			if val == "none" {
				info.Sealed = false
			}
		case "CodeDirectory v":
			if i := strings.Index(val, "flags="); i >= 0 {
				flags := val[i:]
				if strings.Contains(flags, "adhoc") {
					adhoc = true
				}
				if strings.Contains(flags, "linker-signed") {
					info.LinkerSigned = true
				}
			}
		}
	}
	switch {
	case adhoc:
		info.Kind = Adhoc
	case len(info.Authorities) > 0 && strings.HasPrefix(info.Authorities[0], "Developer ID Application:"):
		info.Kind = DeveloperID
	}
	return info
}

// ParseRequirement pulls the designated requirement out of `codesign -d -r-`.
func ParseRequirement(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if _, req, ok := strings.Cut(line, "designated => "); ok {
			return strings.TrimSpace(req)
		}
	}
	return ""
}

// Run executes codesign and friends, returning stdout and stderr together. A
// variable so tests can stand in for the tools.
var Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, fmt.Errorf("%s not found (it ships with macOS): %w", name, err)
	}
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func codesign(ctx context.Context, args ...string) ([]byte, error) {
	return Run(ctx, "codesign", args...)
}

// Verify checks a bundle or file the strict way Gatekeeper does: every nested
// piece of code, the resource seal and the Info.plist binding.
func Verify(ctx context.Context, path string) error {
	out, err := codesign(ctx, "--verify", "--deep", "--strict", "--verbose=2", path)
	if err != nil {
		return describeFailure(err, out)
	}
	return nil
}

// Describe reports what signature path carries. An unsigned path is not an
// error; it comes back as Kind Unsigned.
func Describe(ctx context.Context, path string) (Info, error) {
	out, err := codesign(ctx, "-d", "--verbose=2", path)
	if err != nil {
		if bytes.Contains(out, []byte("not signed at all")) {
			return Info{Kind: Unsigned}, nil
		}
		return Info{}, describeFailure(err, out)
	}
	return Parse(out), nil
}

// Requirement returns path's designated requirement: the rule a later build
// must satisfy to count as the same program.
func Requirement(ctx context.Context, path string) (string, error) {
	out, err := codesign(ctx, "-d", "-r-", path)
	if err != nil {
		return "", describeFailure(err, out)
	}
	req := ParseRequirement(out)
	if req == "" {
		return "", fmt.Errorf("no designated requirement in codesign output for %s", path)
	}
	return req, nil
}

// Satisfies checks that path is validly signed and meets req.
func Satisfies(ctx context.Context, path, req string) error {
	out, err := codesign(ctx, "--verify", "--deep", "--strict", "-R", "="+req, path)
	if err != nil {
		return describeFailure(err, out)
	}
	return nil
}

func describeFailure(err error, out []byte) error {
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("%w: %s", err, msg)
	}
	return err
}
