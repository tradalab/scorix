package runner

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/tradalab/scorix/idl"
	"github.com/tradalab/scorix/idl/scorixpb"
	fieldrules "github.com/tradalab/scorix/validate"
)

func ruled(pf idl.File) bool {
	for _, m := range pf.Messages {
		for _, f := range m.Fields {
			if !f.Rules.Zero() {
				return true
			}
		}
	}
	return false
}

func rulesText(r fieldrules.Rules) string {
	var parts []string
	add := func(on bool, name, value string) {
		if on {
			parts = append(parts, name+": "+value)
		}
	}
	number := func(v *float64) string {
		if v == nil {
			return ""
		}
		return "validate.Bound(" + strconv.FormatFloat(*v, 'g', -1, 64) + ")"
	}
	add(r.Required, "Required", "true")
	add(r.MinLen != 0, "MinLen", strconv.Itoa(r.MinLen))
	add(r.MaxLen != 0, "MaxLen", strconv.Itoa(r.MaxLen))
	add(r.Pattern != "", "Pattern", strconv.Quote(r.Pattern))
	add(r.Min != nil, "Min", number(r.Min))
	add(r.Max != nil, "Max", number(r.Max))
	add(r.MinItems != 0, "MinItems", strconv.Itoa(r.MinItems))
	add(r.MaxItems != 0, "MaxItems", strconv.Itoa(r.MaxItems))
	add(r.Format != 0, "Format", "validate."+formatConsts[r.Format])
	add(len(r.OneOf) > 0, "OneOf", fmt.Sprintf("%#v", r.OneOf))
	return "{" + strings.Join(parts, ", ") + "}"
}

var formatConsts = map[scorixpb.Format]string{
	fieldrules.UUID: "UUID", fieldrules.Email: "Email", fieldrules.URI: "URI", fieldrules.HTTPURL: "HTTPURL",
	fieldrules.Date: "Date", fieldrules.DateTime: "DateTime",
}

var formatNames = map[scorixpb.Format]string{
	fieldrules.UUID: "uuid", fieldrules.Email: "email", fieldrules.URI: "uri", fieldrules.HTTPURL: "uri",
	fieldrules.Date: "date", fieldrules.DateTime: "date-time",
}

func ruledType(f protoField, elem map[string]any) map[string]any {
	if f.Rules.Zero() {
		return orNull(f, shaped(f, elem))
	}
	list := f.Repeated || f.Map
	s := shaped(f, ruledElem(f, elem, !list && !f.Rules.Required))
	if list {
		sized(f, s)
	}
	if f.Rules.Required {
		return s
	}
	return orNull(f, s)
}

func ruledElem(f protoField, elem map[string]any, mayBeEmpty bool) map[string]any {
	r, s, strict := f.Rules, maps.Clone(elem), map[string]any{}
	if r.Min != nil {
		s["minimum"] = *r.Min
	}
	if r.Max != nil {
		s["maximum"] = *r.Max
	}
	single := !f.Repeated && !f.Map
	if least := max(r.MinLen, 1); f.Type == "string" && (r.MinLen > 0 || r.Required && single) || f.Type == "bytes" && r.Required && single {
		if f.Type == "bytes" {
			least = 1
		}
		strict["minLength"] = least
	}
	if f.Type == "string" {
		if r.MaxLen > 0 {
			s["maxLength"] = r.MaxLen
		}
		if r.Pattern != "" {
			strict["pattern"] = r.Pattern
		}
		if name := formatNames[r.Format]; name != "" {
			strict["format"] = name
		}
		if r.Format == scorixpb.Format_HTTP_URL {
			strict["allOf"] = []any{map[string]any{"pattern": "^[hH][tT][tT][pP][sS]?://"}}
		}
		if len(r.OneOf) > 0 {
			strict["enum"] = r.OneOf
		}
	}
	if mayBeEmpty && len(strict) > 0 {
		s["anyOf"] = []any{map[string]any{"maxLength": 0}, strict}
		return s
	}
	maps.Copy(s, strict)
	return s
}

func sized(f protoField, s map[string]any) {
	low, high := "minItems", "maxItems"
	if f.Map {
		low, high = "minProperties", "maxProperties"
	}
	if f.Rules.MaxItems > 0 {
		s[high] = f.Rules.MaxItems
	}
	switch {
	case f.Rules.Required:
		s[low] = max(f.Rules.MinItems, 1)
	case f.Rules.MinItems > 0:
		s["anyOf"] = []any{map[string]any{high: 0}, map[string]any{low: f.Rules.MinItems}}
	}
}

func requiredParam(f protoField, param map[string]any) map[string]any {
	if f.MustBeSent() {
		param["required"] = true
	}
	return param
}
