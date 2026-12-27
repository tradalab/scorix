// Package validate checks a request against the rules its proto declares with (scorix.v1.field).
// Every transport and the desktop bridge call it before a handler, so a handler never has to.
package validate

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tradalab/scorix/fault"
	"github.com/tradalab/scorix/idl/scorixpb"
)

// The formats a string can be held to.
const (
	UUID     = scorixpb.Format_UUID
	Email    = scorixpb.Format_EMAIL
	URI      = scorixpb.Format_URI
	HTTPURL  = scorixpb.Format_HTTP_URL
	Date     = scorixpb.Format_DATE
	DateTime = scorixpb.Format_DATE_TIME
)

// Rules are the checks of one field; the zero value checks nothing.
type Rules struct {
	Required           bool
	MinLen, MaxLen     int
	Pattern            string
	Min, Max           *float64
	MinItems, MaxItems int
	Format             scorixpb.Format
	OneOf              []string
}

// Of reads the rules of a field option; nil has none.
func Of(f *scorixpb.Field) Rules {
	if f == nil {
		return Rules{}
	}
	return Rules{
		Required: f.GetRequired(), MinLen: int(f.GetMinLen()), MaxLen: int(f.GetMaxLen()), Pattern: f.GetPattern(), Min: f.Min, Max: f.Max,
		MinItems: int(f.GetMinItems()), MaxItems: int(f.GetMaxItems()), Format: f.GetFormat(), OneOf: f.GetOneOf(),
	}
}

func (r Rules) Zero() bool {
	return !r.Required && !r.Text() && r.Min == nil && r.Max == nil && !r.Items()
}

// Text reports whether r has a rule only a string or bytes can break.
func (r Rules) Text() bool {
	return r.MinLen != 0 || r.MaxLen != 0 || r.Pattern != "" || r.Format != 0 || len(r.OneOf) > 0
}

// Items reports whether r bounds the size of a list or map.
func (r Rules) Items() bool { return r.MinItems != 0 || r.MaxItems != 0 }

// Bound is a pointer to v, for Min and Max.
func Bound(v float64) *float64 { return &v }

// Violation is one broken rule. It never carries the value, which may be a secret.
type Violation struct {
	// Field is the JSON path, such as items[2].url; the key of a map entry is left out as [*].
	Field   string `json:"field"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

const (
	detail = "fields"
	limit  = 20
)

// Violations are the broken rules err names, nil when it is no refusal of this package.
func Violations(err error) []Violation {
	if fe, ok := errors.AsType[*fault.Error](err); ok {
		v, _ := fe.Details[detail].([]Violation)
		return v
	}
	return nil
}

type report struct {
	found []Violation
	bad   error
}

func (r *report) full() bool { return r.bad != nil || len(r.found) >= limit }

func (r *report) add(field, rule, message string, args ...any) {
	if !r.full() {
		r.found = append(r.found, Violation{Field: field, Rule: rule, Message: fmt.Sprintf(message, args...)})
	}
}

func (r *report) err() error {
	if r.bad != nil {
		return fault.Wrap(fault.CodeInternal, r.bad)
	}
	if len(r.found) == 0 {
		return nil
	}
	parts := make([]string, len(r.found))
	for i, v := range r.found {
		parts[i] = v.Field + " " + v.Message
	}
	return fault.New(fault.CodeInvalid, strings.Join(parts, "; ")).With(detail, r.found)
}

func (r *report) missing(field string) { r.add(field, "required", "is required") }

func (r *report) items(field string, rules Rules, n int) {
	switch {
	case n == 0:
		if rules.Required {
			r.missing(field)
		}
	case n < rules.MinItems:
		r.add(field, "min_items", "must have at least %d items", rules.MinItems)
	case rules.MaxItems > 0 && n > rules.MaxItems:
		r.add(field, "max_items", "must have at most %d items", rules.MaxItems)
	}
}

func (r *report) single(field string, rules Rules, v any) {
	switch x := v.(type) {
	case string:
		if x == "" {
			if rules.Required {
				r.missing(field)
			}
			return
		}
	case []byte:
		if len(x) == 0 {
			if rules.Required {
				r.missing(field)
			}
			return
		}
	}
	r.value(field, rules, v)
}

func (r *report) value(field string, rules Rules, v any) {
	switch x := v.(type) {
	case string:
		r.text(field, rules, x)
	case []byte:
		r.length(field, rules, len(x), "bytes")
	case int64, uint64, float64:
		if rules.Min != nil && !atLeast(x, *rules.Min) {
			r.add(field, "min", "must be at least %s", number(*rules.Min))
		} else if rules.Max != nil && !atMost(x, *rules.Max) {
			r.add(field, "max", "must be at most %s", number(*rules.Max))
		}
	}
}

func number(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func atLeast(v any, bound float64) bool {
	switch x := v.(type) {
	case int64:
		return x >= int64(bound)
	case uint64:
		return bound <= 0 || x >= uint64(bound)
	}
	return v.(float64) >= bound
}

func atMost(v any, bound float64) bool {
	switch x := v.(type) {
	case int64:
		return x <= int64(bound)
	case uint64:
		return bound >= 0 && x <= uint64(bound)
	}
	return v.(float64) <= bound
}

func (r *report) length(field string, rules Rules, n int, unit string) {
	switch {
	case n < rules.MinLen:
		r.add(field, "min_len", "must be at least %d %s", rules.MinLen, unit)
	case rules.MaxLen > 0 && n > rules.MaxLen:
		r.add(field, "max_len", "must be at most %d %s", rules.MaxLen, unit)
	}
}

func (r *report) text(field string, rules Rules, s string) {
	r.length(field, rules, utf8.RuneCountInString(s), "characters")
	if rules.Pattern != "" {
		re, err := compiled(rules.Pattern)
		if err != nil {
			r.bad = fmt.Errorf("the pattern of %s: %w", field, err)
			return
		}
		if !re.MatchString(s) {
			r.add(field, "pattern", "must match %s", rules.Pattern)
		}
	}
	if f, ok := formats[rules.Format]; ok && !f.ok(s) {
		r.add(field, "format", "must be %s", f.name)
	}
	if len(rules.OneOf) > 0 && !slices.Contains(rules.OneOf, s) {
		r.add(field, "one_of", "must be one of %s", strings.Join(rules.OneOf, ", "))
	}
}

var patterns sync.Map

func compiled(p string) (*regexp.Regexp, error) {
	if re, ok := patterns.Load(p); ok {
		return re.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(p)
	if err == nil {
		patterns.Store(p, re)
	}
	return re, err
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

var formats = map[scorixpb.Format]struct {
	name string
	ok   func(string) bool
}{
	UUID: {"a UUID", uuidRe.MatchString},
	Email: {"an email address", func(s string) bool {
		a, err := mail.ParseAddress(s)
		return err == nil && a.Address == s
	}},
	URI: {"an absolute URI", func(s string) bool {
		u, err := url.Parse(s)
		return err == nil && u.IsAbs()
	}},
	HTTPURL: {"an http or https URL", func(s string) bool {
		u, err := url.Parse(s)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
	}},
	Date: {"a date such as 2026-01-31", func(s string) bool {
		_, err := time.Parse(time.DateOnly, s)
		return err == nil
	}},
	DateTime: {"a time such as 2026-01-31T09:00:00Z", func(s string) bool {
		_, err := time.Parse(time.RFC3339, s)
		return err == nil
	}},
}
