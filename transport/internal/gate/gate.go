package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"connectrpc.com/connect"

	"github.com/tradalab/scorix/internal/atdevice"
	"github.com/tradalab/scorix/kernel"
)

const MaxBody = 4 << 20

func Authenticate(ctx context.Context, auth kernel.Authenticator, call kernel.Call) (context.Context, error) {
	ctx, err := auth.Authenticate(ctx, call)
	if err != nil {
		return nil, err
	}
	ctx = atdevice.Clear(ctx)
	p, ok := kernel.PrincipalFrom(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeInternal, errors.New("the authenticator accepted the call without naming a principal"))
	}
	return kernel.Enter(ctx, call.Procedure, p), nil
}

// TooLarge is a request body over the cap of its transport; it answers 413.
type TooLarge struct{ Max int64 }

func (e TooLarge) Error() string { return fmt.Sprintf("the request body is over %d bytes", e.Max) }
func (TooLarge) HTTPStatus() int { return http.StatusRequestEntityTooLarge }

// Cap makes r's body fail with TooLarge past max bytes, or at once when r already says it is longer.
// Zero means MaxBody, below zero no cap.
func Cap(r *http.Request, max int64) error {
	if max == 0 {
		max = MaxBody
	}
	if max < 0 || r.Body == nil {
		return nil
	}
	if r.ContentLength > max {
		return TooLarge{max}
	}
	r.Body = &capped{ReadCloser: r.Body, left: max, max: max}
	return nil
}

type capped struct {
	io.ReadCloser
	left, max int64
}

func (c *capped) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, TooLarge{c.max}
	}
	if int64(len(p))-1 > c.left {
		p = p[:c.left+1]
	}
	n, err := c.ReadCloser.Read(p)
	if int64(n) > c.left {
		n = int(c.left)
		c.left = -1
		return n, TooLarge{c.max}
	}
	c.left -= int64(n)
	return n, err
}

func ReadBody(r *http.Request, max int64) ([]byte, error) {
	if err := Cap(r, max); err != nil {
		return nil, err
	}
	return io.ReadAll(r.Body)
}

func Message(err error) string {
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		return ce.Message()
	}
	return err.Error()
}
