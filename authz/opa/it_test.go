package opa

import (
	"os"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
)

func TestARealOPAHoldsTheSharedModel(t *testing.T) {
	url := os.Getenv("SCORIX_TEST_OPA_URL")
	if os.Getenv("SCORIX_TEST_AUTHZ_IT") != "1" || url == "" {
		t.Skip("set SCORIX_TEST_AUTHZ_IT=1 and SCORIX_TEST_OPA_URL, as authz/it.sh does")
	}
	authztest.Run(t, func(t *testing.T, _ authztest.Model) authz.Engine {
		e, err := New(Options{URL: url, Decision: decisionPath, Filter: filterPath})
		if err != nil {
			t.Fatal(err)
		}
		return e
	})
}
