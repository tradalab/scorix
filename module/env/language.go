package env

import (
	"context"
	"fmt"
	"regexp"

	"github.com/tradalab/scorix/fault"
)

type Language struct {
	// Language is a BCP 47 tag such as vi or pt-BR; empty means the app follows the system.
	Language string `json:"language"`
	// Supported is false where the app cannot have a language of its own: desktop and Android before 13.
	Supported bool `json:"supported"`
}

var languageTagRe = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)

// Language reports the language the app picked for itself apart from the system's.
// JS: scorix.invoke("mod:env:Language")
func (m *EnvModule) Language(ctx context.Context) (*Language, error) {
	return appLanguage(ctx)
}

// SetLanguage gives the app its own language through Android's per-app language setting; an empty
// one follows the system again. It does nothing before Android 13 and is unavailable on desktop.
// JS: scorix.invoke("mod:env:SetLanguage", { language: "vi" })
func (m *EnvModule) SetLanguage(ctx context.Context, l Language) (string, error) {
	if l.Language != "" && !languageTagRe.MatchString(l.Language) {
		return "", fault.New("invalid_request", fmt.Sprintf("language %q must be a BCP 47 tag such as vi or pt-BR, or empty", l.Language))
	}
	if err := setAppLanguage(ctx, l.Language); err != nil {
		return "", err
	}
	return "ok", nil
}
