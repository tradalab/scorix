// Package filelock makes processes take turns changing one file.
package filelock

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const retryEvery = 20 * time.Millisecond

// Acquire waits until this process alone holds path+".lock", or ctx ends. A second Acquire of
// path in the same process waits too. The lock ends with release or with the process.
func Acquire(ctx context.Context, path string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		held, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("filelock: %s: %w", f.Name(), err)
		}
		if held {
			return func() { _ = f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("filelock: another process holds %s: %w", f.Name(), ctx.Err())
		case <-time.After(retryEvery):
		}
	}
}
