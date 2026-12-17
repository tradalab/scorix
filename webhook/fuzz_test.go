package webhook

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func FuzzOnlyTheSignedDeliveryVerifies(f *testing.F) {
	now := time.Unix(1_700_000_000, 0)
	v := Verifier{Source: "billing", Secrets: [][]byte{newKey}, now: func() time.Time { return now }}
	h := signed("m1", now, `{"a":1}`, newKey)
	f.Add("m1", h.Get(HeaderTimestamp), h.Get(HeaderSignature), []byte(`{"a":1}`))
	f.Add("m1", "1700000000", "v1,AAAA v1,", []byte(""))
	f.Add("", "-1", "v2,xyz", []byte("x"))
	f.Fuzz(func(t *testing.T, id, ts, sig string, body []byte) {
		hdr := http.Header{}
		hdr.Set(HeaderID, id)
		hdr.Set(HeaderTimestamp, ts)
		hdr.Set(HeaderSignature, sig)
		if v.Verify(context.Background(), hdr, body) != nil {
			return
		}
		if hdr.Get(HeaderID) != "m1" || string(body) != `{"a":1}` || hdr.Get(HeaderTimestamp) != h.Get(HeaderTimestamp) {
			t.Fatalf("an unsigned delivery verified: id %q ts %q sig %q body %q", id, ts, sig, body)
		}
	})
}
