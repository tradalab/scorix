// Package hostkey keeps the master key of a phone app in a file only a key held by the Android
// Keystore or the iOS Keychain opens.
package hostkey

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/native"
)

// ErrNotFound means no key was made yet, or its file came from another device whose key stayed there.
var ErrNotFound = errors.New("secrets: no master key yet")

const hostHasNoKey = "not_found"

func keyPath(service string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "scorix-keystore", service+".key"), nil
}

// Get returns the key stored under service.
func Get(service string) (string, error) {
	p, err := keyPath(service)
	if err != nil {
		return "", err
	}
	blob, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	out, err := hostapi.Keystore.Open(context.Background(), &hostapi.KeystoreData{Alias: service, Data: blob})
	if refused, ok := errors.AsType[*native.Error](err); ok && refused.Code == hostHasNoKey {
		if err := os.Rename(p, p+".lost"); err != nil {
			return "", err
		}
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return string(out.Data), nil
}

// Set seals value and stores it under service.
func Set(service, value string) error {
	out, err := hostapi.Keystore.Seal(context.Background(), &hostapi.KeystoreData{Alias: service, Data: []byte(value)})
	if err != nil {
		return err
	}
	p, err := keyPath(service)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, out.Data, 0o600)
}
