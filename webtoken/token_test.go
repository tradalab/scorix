package webtoken

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/kernel"
)

func TestTheTokenComesAsBearerOrTheOldCookieAndAWrongOneStops(t *testing.T) {
	auth := Token("s3cret", "scorix_token")
	for _, h := range []http.Header{{"Authorization": {"Bearer s3cret"}}, {"Cookie": {"scorix_token=s3cret"}}} {
		if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: h}); err != nil {
			t.Errorf("%v: %v", h, err)
		}
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: http.Header{"Authorization": {"Bearer nope"}}}); fault.CodeOf(err) != fault.CodeUnauthenticated {
		t.Errorf("wrong: %v", err)
	}
	if _, err := auth.Authenticate(context.Background(), kernel.Call{Header: http.Header{}}); !errors.Is(err, kernel.ErrNotMine) {
		t.Errorf("none: %v", err)
	}
}
