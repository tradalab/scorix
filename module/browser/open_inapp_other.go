//go:build !android

package browser

import "context"

func openInApp(ctx context.Context, url string) error {
	return openURL(ctx, url)
}
