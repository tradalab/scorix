package authz

import (
	"context"
	"slices"
	"testing"

	"github.com/tradalab/scorix/kernel"
)

func TestAllowManyDecidesEveryResourceInOneBatch(t *testing.T) {
	e := batchEngine{&fakeEngine{allow: map[string]bool{"ana doc.read doc:1": true, "ana doc.read doc:3": true}}}
	a := New(e, Options{})
	got, err := a.AllowMany(context.Background(), ana, "doc.read", []kernel.Resource{{Type: "doc", ID: "1"}, {Type: "doc", ID: "2"}, {Type: "doc", ID: "3"}})
	if err != nil || !slices.Equal(got, []bool{true, false, true}) || e.batches != 1 {
		t.Fatalf("%v %v, batches %d", got, err, e.batches)
	}
}
