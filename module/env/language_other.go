//go:build !android

package env

import (
	"context"

	"github.com/tradalab/scorix/fault"
)

func appLanguage(context.Context) (*Language, error) {
	return &Language{}, nil
}

func setAppLanguage(context.Context, string) error {
	return fault.New(fault.CodeUnavailable, "an app language of its own exists only on Android 13 and later")
}
