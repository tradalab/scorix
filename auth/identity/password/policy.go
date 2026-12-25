package password

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Policy is what a new password must satisfy. Min defaults to 8 characters; Max defaults to 128
// and is never below 64. A password on the common list is refused unless AllowCommon, and one made
// only of Words, whatever the case, digits and punctuation around them, always is.
type Policy struct {
	Min, Max    int
	AllowCommon bool
	Words       []string
}

// SingleFactorMin is the shortest password that signs in alone, with no second factor
// (NIST SP 800-63B-4 3.1.1.2); Policy.Min still bounds one used with a second factor.
const SingleFactorMin = 15

// MinLen is the minimum length p asks for, its default filled in.
func (p Policy) MinLen() int {
	if p.Min > 0 {
		return p.Min
	}
	return defaultMin
}

const (
	defaultMin = 8
	defaultMax = 128
	floorMax   = 64
)

var (
	// ErrTooShort is a password under the Policy's minimum length.
	ErrTooShort = errors.New("password: too short")
	// ErrTooLong is a password over the Policy's maximum length.
	ErrTooLong = errors.New("password: too long")
	// ErrCommon is a password on the list of the most common passwords.
	ErrCommon = errors.New("password: one of the most commonly used passwords")
	// ErrPersonal is a password equal to a personal value, or made only of them and Policy.Words.
	ErrPersonal = errors.New("password: made only of the account's own names or this app's")
)

//go:embed common.txt.gz
var commonGz []byte

// CommonNotice is the license of the embedded common-password list (SecLists, MIT), for an
// app's third-party notices.
//
//go:embed common.LICENSE
var CommonNotice string

var common = sync.OnceValues(func() (map[string]struct{}, error) {
	zr, err := gzip.NewReader(bytes.NewReader(commonGz))
	if err != nil {
		return nil, fmt.Errorf("password: common list: %w", err)
	}
	set := make(map[string]struct{}, 10_001)
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		if line := sc.Text(); line != "" {
			set[line] = struct{}{}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("password: common list: %w", err)
	}
	return set, nil
})

// Check reports why pw may not be set under p, or nil. pw is taken exactly as received: no
// trimming, truncation or case folding. personal holds the account's own values, as
// the login, which count as Policy.Words and which pw may not equal.
func Check(pw string, p Policy, personal ...string) error {
	minLen, maxLen := p.MinLen(), p.Max
	if maxLen <= 0 {
		maxLen = defaultMax
	}
	maxLen = max(maxLen, floorMax)
	n := utf8.RuneCountInString(pw)
	if n < minLen {
		return fmt.Errorf("%w: use at least %d characters", ErrTooShort, minLen)
	}
	if n > maxLen {
		return fmt.Errorf("%w: use at most %d characters", ErrTooLong, maxLen)
	}
	for _, v := range personal {
		if v != "" && v == pw {
			return ErrPersonal
		}
	}
	if madeOf(pw, append(slices.Clone(p.Words), personal...)) {
		return ErrPersonal
	}
	if p.AllowCommon {
		return nil
	}
	set, err := common()
	if err != nil {
		return err
	}
	if _, ok := set[pw]; ok {
		return ErrCommon
	}
	return nil
}

const minWord = 3

func letters(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) })
}

func madeOf(pw string, names []string) bool {
	text := strings.Join(letters(pw), "")
	if text == "" {
		return false
	}
	var words []string
	for _, n := range names {
		parts := letters(n)
		for _, w := range append(parts, strings.Join(parts, "")) {
			if utf8.RuneCountInString(w) >= minWord {
				words = append(words, w)
			}
		}
	}
	reached := make([]bool, len(text)+1)
	reached[0] = true
	for i := range text {
		if !reached[i] {
			continue
		}
		for _, w := range words {
			if strings.HasPrefix(text[i:], w) {
				reached[i+len(w)] = true
			}
		}
	}
	return reached[len(text)]
}
