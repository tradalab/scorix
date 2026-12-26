//go:build android || ios

package secrets

import "github.com/tradalab/scorix/secrets/internal/hostkey"

var errKeyNotFound = hostkey.ErrNotFound

func keyGet(service string) (string, error) { return hostkey.Get(service) }

func keySet(service, value string) error { return hostkey.Set(service, value) }
