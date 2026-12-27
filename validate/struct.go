package validate

import (
	"fmt"
	"reflect"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Ruled is a plain Go request type, such as the types `scorix generate` writes, that lists the rules
// of its fields by JSON key on a value receiver.
type Ruled interface{ FieldRules() map[string]Rules }

var (
	ruledType = reflect.TypeFor[Ruled]()
	protoType = reflect.TypeFor[proto.Message]()
	ruledGo   sync.Map
)

// Has reports whether a value of t, a Go type or a generated proto message, may break a rule.
func Has(t reflect.Type) bool {
	if has, ok := ruledGo.Load(t); ok {
		return has.(bool)
	}
	has := hasRules(t, map[reflect.Type]bool{})
	ruledGo.Store(t, has)
	return has
}

func hasRules(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	if t.Kind() == reflect.Pointer && t.Implements(protoType) {
		return ruled(reflect.Zero(t).Interface().(proto.Message).ProtoReflect().Descriptor(), map[protoreflect.FullName]bool{})
	}
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return hasRules(t.Elem(), seen)
	case reflect.Struct:
		if t.Implements(ruledType) {
			return true
		}
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() && hasRules(f.Type, seen) {
				return true
			}
		}
	}
	return false
}

// Struct is Message for a plain Go value, following the types that are Ruled.
func Struct(v any) error {
	var r report
	r.goValue("", reflect.ValueOf(v))
	return r.err()
}

func (r *report) goValue(path string, v reflect.Value) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct || !Has(v.Type()) {
		return
	}
	var rules map[string]Rules
	if x, ok := v.Interface().(Ruled); ok {
		rules = x.FieldRules()
	}
	for i := 0; i < v.NumField() && !r.full(); i++ {
		sf := v.Type().Field(i)
		key, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if !sf.IsExported() || key == "" || key == "-" {
			continue
		}
		r.goField(path+key, rules[key], v.Field(i))
	}
}

func (r *report) goField(name string, rules Rules, v reflect.Value) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			if rules.Required {
				r.missing(name)
			}
			return
		}
		v = v.Elem()
	} else if rules.Required && v.Kind() >= reflect.Int && v.Kind() <= reflect.Float64 && v.IsZero() {
		r.missing(name)
		return
	}
	switch {
	case v.Kind() == reflect.Struct && v.IsZero():
		if rules.Required {
			r.missing(name)
		}
	case v.Kind() == reflect.Struct:
		r.goValue(name+".", v)
	case v.Kind() == reflect.Map:
		r.items(name, rules, v.Len())
		for it := v.MapRange(); it.Next() && !r.full(); {
			r.goValue(name+"[*].", it.Value())
		}
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() != reflect.Uint8:
		r.items(name, rules, v.Len())
		for i := 0; i < v.Len() && !r.full(); i++ {
			at := fmt.Sprintf("%s[%d]", name, i)
			if x := scalarOf(v.Index(i)); x != nil {
				r.value(at, rules, x)
			} else {
				r.goValue(at+".", v.Index(i))
			}
		}
	default:
		r.single(name, rules, scalarOf(v))
	}
}

func scalarOf(v reflect.Value) any {
	switch {
	case v.Kind() == reflect.String:
		return v.String()
	case v.CanInt():
		return v.Int()
	case v.CanUint():
		return v.Uint()
	case v.CanFloat():
		return v.Float()
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8:
		return v.Bytes()
	}
	return nil
}
