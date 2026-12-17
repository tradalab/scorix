package identity

import (
	"errors"
	"strings"
	"time"
	"unicode"
)

var (
	// ErrBadLocale is a locale that is not a well-formed BCP 47 language tag.
	ErrBadLocale = errors.New("identity: the locale is not a BCP 47 language tag such as en-US")
	// ErrBadZone is a zoneinfo that is not a zone of the IANA time zone database.
	ErrBadZone = errors.New("identity: the zoneinfo is not an IANA time zone such as Europe/Paris")
	// ErrBadText is a login, name or email holding a control character, such as a line break.
	ErrBadText = errors.New("identity: a login, name or email may not hold a control character such as a line break")
)

// CheckText is ErrBadText when s holds a control character (Unicode Cc), as a line break that
// would split a mail header.
func CheckText(s string) error {
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return ErrBadText
	}
	return nil
}

// NormalizeLocale is tag as a well-formed BCP 47 language tag (RFC 5646 2.1), "" for "", or
// ErrBadLocale. An underscore separator, as en_US, is read as a dash (OIDC Core 5.1).
func NormalizeLocale(tag string) (string, error) {
	if tag == "" {
		return "", nil
	}
	tag = strings.ReplaceAll(tag, "_", "-")
	if len(tag) > 64 || !wellFormedTag(strings.Split(tag, "-")) {
		return "", ErrBadLocale
	}
	return tag, nil
}

// CheckZone is nil for "" and for a zone time.LoadLocation knows, else ErrBadZone. A host
// without a zone database knows only UTC; build with -tags timetzdata to embed one.
func CheckZone(zone string) error {
	if zone == "" {
		return nil
	}
	if len(zone) > 64 || strings.HasPrefix(zone, "/") || strings.Contains(zone, "..") || zone == "Local" {
		return ErrBadZone
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return ErrBadZone
	}
	return nil
}

func wellFormedTag(parts []string) bool {
	if len(parts) == 0 {
		return false
	}
	if strings.EqualFold(parts[0], "x") {
		return privateUse(parts[1:])
	}
	i := 0
	lang := parts[i]
	if !alpha(lang) || len(lang) < 2 || len(lang) > 8 || len(lang) == 4 {
		return false
	}
	i++
	if len(lang) <= 3 {
		for n := 0; n < 3 && i < len(parts) && len(parts[i]) == 3 && alpha(parts[i]); n++ {
			i++
		}
	}
	if i < len(parts) && len(parts[i]) == 4 && alpha(parts[i]) {
		i++
	}
	if i < len(parts) && (len(parts[i]) == 2 && alpha(parts[i]) || len(parts[i]) == 3 && digits(parts[i])) {
		i++
	}
	for i < len(parts) && variant(parts[i]) {
		i++
	}
	for i < len(parts) && len(parts[i]) == 1 && !strings.EqualFold(parts[i], "x") && alnum(parts[i]) {
		i++
		n := 0
		for i < len(parts) && len(parts[i]) >= 2 && len(parts[i]) <= 8 && alnum(parts[i]) {
			i++
			n++
		}
		if n == 0 {
			return false
		}
	}
	if i < len(parts) && strings.EqualFold(parts[i], "x") {
		return privateUse(parts[i+1:])
	}
	return i == len(parts)
}

func privateUse(parts []string) bool {
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		if len(p) < 1 || len(p) > 8 || !alnum(p) {
			return false
		}
	}
	return true
}

func variant(p string) bool {
	switch {
	case len(p) >= 5 && len(p) <= 8:
		return alnum(p)
	case len(p) == 4:
		return p[0] >= '0' && p[0] <= '9' && alnum(p)
	}
	return false
}

func alpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i] | 0x20; c < 'a' || c > 'z' {
			return false
		}
	}
	return s != ""
}

func digits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

func alnum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c|0x20 < 'a' || c|0x20 > 'z') {
			return false
		}
	}
	return s != ""
}
