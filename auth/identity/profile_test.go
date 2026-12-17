package identity

import (
	"errors"
	"testing"
	_ "time/tzdata"
)

func TestALocaleMustBeAWellFormedBCP47Tag(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "en": "en", "en-US": "en-US", "vi-VN": "vi-VN", "en_US": "en-US", "zh-Hant-TW": "zh-Hant-TW",
		"sr-Latn-RS": "sr-Latn-RS", "de-CH-1996": "de-CH-1996", "es-419": "es-419", "en-US-u-ca-gregory": "en-US-u-ca-gregory",
		"x-private": "x-private", "en-x-twain": "en-x-twain",
	} {
		if got, err := NormalizeLocale(in); err != nil || got != want {
			t.Errorf("NormalizeLocale(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"e", "en-", "-en", "en--US", "12", "english-is-not-a-tag", "en-US-u", "abcd", "en US", "<script>"} {
		if _, err := NormalizeLocale(bad); !errors.Is(err, ErrBadLocale) {
			t.Errorf("NormalizeLocale(%q) = %v, want ErrBadLocale", bad, err)
		}
	}
}

func TestAZoneMustBeInTheIANADatabase(t *testing.T) {
	for _, ok := range []string{"", "UTC", "Europe/Paris", "Asia/Ho_Chi_Minh", "America/Los_Angeles"} {
		if err := CheckZone(ok); err != nil {
			t.Errorf("CheckZone(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"Mars/Olympus_Mons", "../../etc/passwd", "/etc/localtime", "Local", "+07:00"} {
		if err := CheckZone(bad); !errors.Is(err, ErrBadZone) {
			t.Errorf("CheckZone(%q) = %v, want ErrBadZone", bad, err)
		}
	}
}
