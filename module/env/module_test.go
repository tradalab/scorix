package env

import (
	"context"
	"runtime"
	"testing"

	"github.com/tradalab/scorix/fault"
)

func TestInfo(t *testing.T) {
	m := New()
	m.appName = "Demo"
	m.appVersion = "1.2.3"
	info, err := m.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Platform != runtime.GOOS || info.Arch != runtime.GOARCH {
		t.Fatalf("platform/arch = %s/%s", info.Platform, info.Arch)
	}
	if info.AppName != "Demo" || info.AppVersion != "1.2.3" {
		t.Fatalf("app identity = %s/%s", info.AppName, info.AppVersion)
	}
	if runtime.GOOS == "windows" {
		if info.Locale == "" {
			t.Fatal("locale empty on windows")
		}
		if info.DarkMode == nil {
			t.Fatal("darkMode unreadable on windows")
		}
	}
}

func TestSetLanguageTakesATagOrEmpty(t *testing.T) {
	m := New()
	for _, bad := range []string{"vi_VN", "v", "vi--VN", "<script>"} {
		if _, err := m.SetLanguage(context.Background(), Language{Language: bad}); fault.CodeOf(err) != "invalid_request" {
			t.Errorf("%q: err = %v, want invalid_request", bad, err)
		}
	}
	for _, ok := range []string{"", "vi", "pt-BR", "zh-Hant-TW"} {
		if _, err := m.SetLanguage(context.Background(), Language{Language: ok}); fault.CodeOf(err) != fault.CodeUnavailable {
			t.Errorf("%q: err = %v, want code unavailable on desktop", ok, err)
		}
	}
}

func TestLanguageOnDesktopFollowsTheSystem(t *testing.T) {
	l, err := New().Language(context.Background())
	if err != nil || l.Language != "" || l.Supported {
		t.Fatalf("Language = %+v, %v; want empty and unsupported", l, err)
	}
}
