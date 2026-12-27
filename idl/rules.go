package idl

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"

	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/tradalab/scorix/validate"
)

const exactInt = 1 << 53

var (
	unsigned = []protoreflect.Kind{protoreflect.Uint32Kind, protoreflect.Uint64Kind, protoreflect.Fixed32Kind, protoreflect.Fixed64Kind}
	integers = append([]protoreflect.Kind{
		protoreflect.Int32Kind, protoreflect.Int64Kind, protoreflect.Sint32Kind, protoreflect.Sint64Kind, protoreflect.Sfixed32Kind, protoreflect.Sfixed64Kind,
	}, unsigned...)
	numbers = append([]protoreflect.Kind{protoreflect.FloatKind, protoreflect.DoubleKind}, integers...)
)

func rulesFit(f protoreflect.FieldDescriptor, r validate.Rules) error {
	kind, single := f.Kind(), !f.IsList() && !f.IsMap()
	bounded := r.Min != nil || r.Max != nil
	switch {
	case r.Zero():
		return nil
	case f.IsMap() && (r.Text() || bounded):
		return errors.New("is a map, which takes only required, min_items and max_items")
	case r.Items() && single:
		return errors.New("has min_items or max_items but is not repeated or a map")
	case kind == protoreflect.BytesKind && (r.Pattern != "" || r.Format != 0 || len(r.OneOf) > 0):
		return errors.New("is bytes, which takes only min_len and max_len of the text rules")
	case r.Text() && kind != protoreflect.StringKind && kind != protoreflect.BytesKind:
		return fmt.Errorf("has a text rule but is a %s", kind)
	case bounded && !slices.Contains(numbers, kind):
		return fmt.Errorf("has min or max but is a %s; use min_len and max_len for text, min_items and max_items for a list", kind)
	case r.Required && single && !f.HasPresence() && (kind == protoreflect.BoolKind || slices.Contains(numbers, kind)):
		return fmt.Errorf("is required but is a plain %s, where 0 or false reads the same as not sent; declare it optional", kind)
	case r.MinLen < 0 || r.MaxLen < 0 || r.MinItems < 0 || r.MaxItems < 0:
		return errors.New("has a negative length or count")
	case r.MaxLen > 0 && r.MinLen > r.MaxLen, r.MaxItems > 0 && r.MinItems > r.MaxItems, r.Min != nil && r.Max != nil && *r.Min > *r.Max:
		return errors.New("has a lower bound above its upper one, so no value passes")
	case slices.Contains(r.OneOf, ""):
		return errors.New("lists an empty string in one_of; leave required out to allow an empty value")
	}
	for _, b := range []*float64{r.Min, r.Max} {
		switch {
		case b == nil:
		case math.IsNaN(*b) || math.IsInf(*b, 0):
			return errors.New("has a bound that is not a finite number")
		case slices.Contains(integers, kind) && (*b != math.Trunc(*b) || math.Abs(*b) > exactInt):
			return fmt.Errorf("is a %s, whose bound must be a whole number within 2^53", kind)
		case slices.Contains(unsigned, kind) && *b < 0:
			return fmt.Errorf("is a %s, which is never below 0", kind)
		}
	}
	if _, err := regexp.Compile(r.Pattern); err != nil {
		return fmt.Errorf("has a pattern that is not RE2: %w", err)
	}
	return nil
}

func tighter(o, n validate.Rules) []string {
	var out []string
	add := func(on bool, format string, args ...any) {
		if on {
			out = append(out, fmt.Sprintf(format, args...))
		}
	}
	add(n.MinLen > o.MinLen, "must be at least %d long", n.MinLen)
	add(n.MaxLen > 0 && (o.MaxLen == 0 || n.MaxLen < o.MaxLen), "must be at most %d long", n.MaxLen)
	add(n.MinItems > o.MinItems, "must have at least %d items", n.MinItems)
	add(n.MaxItems > 0 && (o.MaxItems == 0 || n.MaxItems < o.MaxItems), "must have at most %d items", n.MaxItems)
	add(n.Min != nil && (o.Min == nil || *n.Min > *o.Min), "must be at least %v", deref(n.Min))
	add(n.Max != nil && (o.Max == nil || *n.Max < *o.Max), "must be at most %v", deref(n.Max))
	add(n.Pattern != "" && n.Pattern != o.Pattern, "must match %s", n.Pattern)
	add(n.Format != 0 && n.Format != o.Format, "must have the format %s", n.Format)
	add(len(n.OneOf) > 0 && (len(o.OneOf) == 0 || slices.ContainsFunc(o.OneOf, func(s string) bool { return !slices.Contains(n.OneOf, s) })), "must be one of %v", n.OneOf)
	return out
}

func deref(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func (d *diff) rules(before, after File) {
	was, received, still := messagesByName(before), before.Received(), after.Received()
	for _, m := range after.Messages {
		o, ok := was[m.Name]
		if !ok || !received[m.Name] || !still[m.Name] {
			continue
		}
		old := map[string]Field{}
		for _, f := range o.Fields {
			old[f.Name] = f
		}
		for _, f := range m.Fields {
			prev, had := old[f.Name]
			var broken []string
			if f.MustBeSent() && !prev.MustBeSent() {
				broken = append(broken, "is required")
			}
			if had {
				broken = append(broken, tighter(prev.Rules, f.Rules)...)
			}
			for _, what := range broken {
				d.add(Contract, "message "+m.Name, "field %s %s now, so a caller that breaks that is refused", f.Name, what)
			}
		}
	}
}
