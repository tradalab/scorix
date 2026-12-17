package openfga

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/tradalab/scorix/authz"
	"github.com/tradalab/scorix/authz/authztest"
	"github.com/tradalab/scorix/authz/internal/remote"
)

func TestARealOpenFGAHoldsTheSharedModel(t *testing.T) {
	url := os.Getenv("SCORIX_TEST_OPENFGA_URL")
	if os.Getenv("SCORIX_TEST_AUTHZ_IT") != "1" || url == "" {
		t.Skip("set SCORIX_TEST_AUTHZ_IT=1 and SCORIX_TEST_OPENFGA_URL, as authz/it.sh does")
	}
	raw, err := os.ReadFile("testdata/model.json")
	if err != nil {
		t.Fatal(err)
	}
	var model map[string]any
	if err := json.Unmarshal(raw, &model); err != nil {
		t.Fatal(err)
	}
	c, err := remote.New("openfga-it", url)
	if err != nil {
		t.Fatal(err)
	}
	authztest.Run(t, func(t *testing.T, m authztest.Model) authz.Engine {
		ctx := context.Background()
		var st struct {
			ID string `json:"id"`
		}
		if err := c.Do(ctx, http.MethodPost, c.Path("stores"), map[string]any{"name": "scorix-authz-it"}, "", &st); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Do(context.Background(), http.MethodDelete, c.Path("stores", st.ID), nil, "", nil) })
		var mod struct {
			ID string `json:"authorization_model_id"`
		}
		if err := c.Do(ctx, http.MethodPost, c.Path("stores", st.ID, "authorization-models"), model, "", &mod); err != nil {
			t.Fatal(err)
		}
		e, err := New(Options{URL: url, StoreID: st.ID, ModelID: mod.ID, Consistency: "HIGHER_CONSISTENCY"})
		if err != nil {
			t.Fatal(err)
		}
		load(t, e, m)
		return e
	})
}
