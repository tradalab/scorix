package env

import (
	"context"

	"github.com/tradalab/scorix/internal/hostapi"
	"github.com/tradalab/scorix/native"
)

func appLanguage(ctx context.Context) (*Language, error) {
	l, err := hostapi.Locale.Get(ctx, &hostapi.Empty{})
	if err != nil {
		return nil, native.Fault(err)
	}
	return &Language{Language: l.Language, Supported: l.Supported}, nil
}

func setAppLanguage(ctx context.Context, tag string) error {
	_, err := hostapi.Locale.Set(ctx, &hostapi.AppLocale{Language: tag})
	return native.Fault(err)
}
