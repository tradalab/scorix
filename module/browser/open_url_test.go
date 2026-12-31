package browser

import (
	"context"
	"encoding/json"
	"testing"
)

func TestOpenUrlRequestTakesBothShapes(t *testing.T) {
	for _, raw := range []string{`"https://example.com"`, `{"url":"https://example.com"}`} {
		var r OpenUrlRequest
		if err := json.Unmarshal([]byte(raw), &r); err != nil || r.URL != "https://example.com" {
			t.Errorf("%s: got %q, %v", raw, r.URL, err)
		}
	}
	var r OpenUrlRequest
	if err := json.Unmarshal([]byte(`42`), &r); err == nil {
		t.Error("a number was taken as a request")
	}
}

func TestOpenInAppRefusesWhatOpenExternalRefuses(t *testing.T) {
	for _, url := range []string{"", "example.com/x", "file:///etc/passwd", "javascript:alert(1)", "intent://x#Intent;end"} {
		if err := OpenInApp(context.Background(), url); err == nil {
			t.Errorf("%q was opened in the app", url)
		}
	}
	var r OpenUrlRequest
	if err := json.Unmarshal([]byte(`{"url":"https://example.com","inApp":true}`), &r); err != nil || !r.InApp {
		t.Errorf("inApp was not read: %+v %v", r, err)
	}
}
