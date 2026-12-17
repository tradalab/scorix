package redact

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
)

// LogJSON is raw, a JSON request for a value of Go type t, as a log line or audit record may
// carry it: keys t has no field for dropped, fields tagged scorix:"secret" or "write_only"
// dropped, scorix:"pii" strings Masked and other PII dropped; nil when raw is not JSON.
func LogJSON(t reflect.Type, raw []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return nil
	}
	out, err := json.Marshal(cleanJSON(t, v))
	if err != nil {
		return nil
	}
	return out
}

func cleanJSON(t reflect.Type, v any) any {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return v
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, ok := v.(map[string]any)
		if !ok {
			return v
		}
		out := map[string]any{}
		for k, val := range obj {
			sf, ok := jsonField(t, k)
			if !ok {
				continue
			}
			switch classes := strings.Split(sf.Tag.Get("scorix"), ","); {
			case contains(classes, "secret"), contains(classes, "write_only"):
			case contains(classes, "pii"):
				if _, isString := val.(string); isString {
					out[k] = Masked
				}
			default:
				out[k] = cleanJSON(sf.Type, val)
			}
		}
		return out
	case reflect.Slice, reflect.Array:
		list, ok := v.([]any)
		if !ok {
			return v
		}
		for i := range list {
			list[i] = cleanJSON(t.Elem(), list[i])
		}
		return list
	case reflect.Map:
		obj, ok := v.(map[string]any)
		if !ok {
			return v
		}
		for k := range obj {
			obj[k] = cleanJSON(t.Elem(), obj[k])
		}
		return obj
	}
	return v
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if strings.TrimSpace(x) == s {
			return true
		}
	}
	return false
}

func jsonField(t reflect.Type, key string) (reflect.StructField, bool) {
	var folded *reflect.StructField
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		switch {
		case name == "-":
		case name == key:
			return sf, true
		case name == "" && folded == nil && strings.EqualFold(sf.Name, key):
			folded = &sf
		}
	}
	if folded != nil {
		return *folded, true
	}
	return reflect.StructField{}, false
}
