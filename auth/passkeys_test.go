package auth

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tradalab/scorix/app"
	"github.com/tradalab/scorix/fault"
)

func TestThePasskeyCommandsAnswerInTheShapeTheShellExpects(t *testing.T) {
	masterKey(t)
	t.Setenv("SCORIX_WEB_PASSKEYS", "1")
	t.Setenv("SCORIX_WEB_ORIGIN", "https://app.example")
	u := bootUsers(t, filepath.Join(t.TempDir(), "app.db"))
	_, ana := u.person(t, "ana")
	list, err := u.call(ana, "sys:auth:me:passkeys:list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := list["passkeys"].([]any); !ok || len(got) != 0 {
		t.Fatalf("list = %v, want an empty passkeys list", list)
	}
	begin, err := u.call(ana, "sys:auth:me:passkeys:begin", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	options, _ := begin["options"].(map[string]any)
	rp, _ := options["rp"].(map[string]any)
	if options["challenge"] == nil || options["user"] == nil || options["publicKey"] != nil || rp["id"] != "app.example" {
		t.Fatalf("begin = %v, want creation options without the publicKey wrapper for rp app.example", begin)
	}
	_, err = u.call(ana, "sys:auth:me:passkeys:finish", map[string]any{"label": "laptop", "credential": map[string]any{"id": "AAAA", "type": "public-key"}})
	if fault.CodeOf(err) != fault.CodeInvalid {
		t.Fatalf("finish with a forged credential = %v, want invalid", err)
	}
	if _, err := u.call(ana, "sys:auth:me:passkeys:rename", map[string]any{"id": "AAAA", "label": "x"}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("rename of an unknown passkey = %v, want not_found", err)
	}
	if _, err := u.call(ana, "sys:auth:me:passkeys:delete", map[string]any{"id": "AAAA"}); fault.CodeOf(err) != fault.CodeNotFound {
		t.Fatalf("delete of an unknown passkey = %v, want not_found", err)
	}
	if _, err := u.call(context.Background(), "sys:auth:me:passkeys:list", map[string]any{}); err == nil {
		t.Fatal("a caller with no user listed passkeys")
	}
}

func TestPasskeysWithoutAPublicOriginStopStartup(t *testing.T) {
	t.Setenv("SCORIX_WEB_LOCAL", "1")
	t.Setenv("SCORIX_WEB_PASSKEYS", "1")
	a, err := newApp(app.Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.web().err; err == nil || !strings.Contains(err.Error(), "SCORIX_WEB_ORIGIN") {
		t.Fatalf("startup error = %v, want one naming SCORIX_WEB_ORIGIN", err)
	}
}
