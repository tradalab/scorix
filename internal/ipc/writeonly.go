package ipc

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/tradalab/scorix/kernel"
	"github.com/tradalab/scorix/redact"
)

// SetRevealSecrets lets write_only fields of a proto.Message result reach a caller whose
// Via is kernel.ViaIPC; every other caller still gets them cleared.
func (r *Registry) SetRevealSecrets(on bool) {
	r.mu.Lock()
	r.reveal = on
	r.mu.Unlock()
}

func (r *Registry) revealsTo(ctx context.Context) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.reveal && kernel.ViaFrom(ctx) == kernel.ViaIPC
}

func (r *Registry) outgoing(ctx context.Context, v any) any {
	if r.revealsTo(ctx) {
		return v
	}
	if msg, ok := v.(proto.Message); ok {
		return redact.Response(msg)
	}
	if !holdsWriteOnly(reflect.ValueOf(v)) {
		return v
	}
	data, err := json.Marshal(v)
	if err != nil {
		return v
	}
	out, _ := hideGo(reflect.ValueOf(v), data, false)
	return out
}

func (r *Registry) encode(ctx context.Context, v any) (json.RawMessage, error) {
	if r.revealsTo(ctx) {
		return json.Marshal(v)
	}
	msg, ok := v.(proto.Message)
	if !ok {
		data, err := json.Marshal(v)
		if err != nil || !holdsWriteOnly(reflect.ValueOf(v)) {
			return data, err
		}
		out, _ := hideGo(reflect.ValueOf(v), data, true)
		return out, nil
	}
	hidden := redact.Response(msg)
	data, err := json.Marshal(hidden)
	if err != nil || hidden == msg {
		return data, err
	}
	if marked, changed := markSet(msg.ProtoReflect(), data); changed {
		return marked, nil
	}
	return data, nil
}

func markSet(m protoreflect.Message, raw json.RawMessage) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw, false
	}
	changed := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if o := fd.ContainingOneof(); o != nil && !o.IsSynthetic() {
			return true
		}
		key := string(fd.Name())
		if redact.WriteOnly(fd) {
			obj[key+"Set"] = json.RawMessage("true")
			changed = true
			return true
		}
		sub, ok := obj[key]
		if !ok {
			return true
		}
		var out json.RawMessage
		var did bool
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				out, did = markMap(v.Map(), sub)
			}
		case fd.Kind() != protoreflect.MessageKind || fd.Message().FullName() == "google.protobuf.Any":
		case fd.IsList():
			out, did = markList(v.List(), sub)
		default:
			out, did = markSet(v.Message(), sub)
		}
		if did {
			obj[key] = out
			changed = true
		}
		return true
	})
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return raw, false
	}
	return out, true
}

func markList(l protoreflect.List, raw json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) != l.Len() {
		return raw, false
	}
	changed := false
	for i := range items {
		if out, did := markSet(l.Get(i).Message(), items[i]); did {
			items[i], changed = out, true
		}
	}
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(items)
	return out, err == nil
}

func markMap(mv protoreflect.Map, raw json.RawMessage) (json.RawMessage, bool) {
	var entries map[string]json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return raw, false
	}
	changed := false
	mv.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		key := fmt.Sprint(k.Interface())
		if sub, ok := entries[key]; ok {
			if out, did := markSet(v.Message(), sub); did {
				entries[key], changed = out, true
			}
		}
		return true
	})
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(entries)
	return out, err == nil
}

var (
	writeOnlyStruct = reflect.TypeFor[redact.WriteOnlyStruct]()
	goHiders        sync.Map
)

func mayHideGo(t reflect.Type) bool {
	if t == nil {
		return false
	}
	if c, ok := goHiders.Load(t); ok {
		return c.(bool)
	}
	may := mayHideType(t, map[reflect.Type]bool{})
	goHiders.Store(t, may)
	return may
}

func mayHideType(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] {
		return false
	}
	seen[t] = true
	if t.Implements(writeOnlyStruct) {
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		return mayHideType(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); marshaled(f) && mayHideType(f.Type, seen) {
				return true
			}
		}
	}
	return false
}

func holdsWriteOnly(v reflect.Value) bool {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	if !v.IsValid() || !mayHideGo(v.Type()) {
		return false
	}
	if v.Type().Implements(writeOnlyStruct) {
		return true
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if holdsWriteOnly(v.Index(i)) {
				return true
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if holdsWriteOnly(it.Value()) {
				return true
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if marshaled(v.Type().Field(i)) && holdsWriteOnly(v.Field(i)) {
				return true
			}
		}
	}
	return false
}

func hideGo(v reflect.Value, raw json.RawMessage, flag bool) (json.RawMessage, bool) {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return raw, false
		}
		v = v.Elem()
	}
	if !mayHideGo(v.Type()) {
		return raw, false
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || len(items) != v.Len() {
			return raw, false
		}
		changed := false
		for i := range items {
			if out, did := hideGo(v.Index(i), items[i], flag); did {
				items[i], changed = out, true
			}
		}
		return remarshal(raw, items, changed)
	case reflect.Map:
		var entries map[string]json.RawMessage
		if json.Unmarshal(raw, &entries) != nil {
			return raw, false
		}
		changed := false
		for it := v.MapRange(); it.Next(); {
			key := fmt.Sprint(it.Key().Interface())
			if sub, ok := entries[key]; ok {
				if out, did := hideGo(it.Value(), sub, flag); did {
					entries[key], changed = out, true
				}
			}
		}
		return remarshal(raw, entries, changed)
	case reflect.Struct:
		return hideStruct(v, raw, flag)
	}
	return raw, false
}

func hideStruct(v reflect.Value, raw json.RawMessage, flag bool) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return raw, false
	}
	return remarshal(raw, obj, hideFields(v, obj, flag))
}

func hideFields(v reflect.Value, obj map[string]json.RawMessage, flag bool) bool {
	changed := false
	for _, key := range writeOnlyKeys(v.Type()) {
		val, present := obj[key]
		if !present {
			continue
		}
		delete(obj, key)
		changed = true
		if flag && !zeroJSON(val) {
			obj[key+"Set"] = json.RawMessage("true")
		}
	}
	t := v.Type()
	for i := range t.NumField() {
		f := t.Field(i)
		if inner, ok := inlined(f, v.Field(i)); ok {
			changed = hideFields(inner, obj, flag) || changed
			continue
		}
		key, ok := jsonKey(f)
		if !ok {
			continue
		}
		sub, present := obj[key]
		if !present {
			continue
		}
		if out, did := hideGo(v.Field(i), sub, flag); did {
			obj[key], changed = out, true
		}
	}
	return changed
}

func writeOnlyKeys(t reflect.Type) (keys []string) {
	w, ok := reflect.Zero(t).Interface().(redact.WriteOnlyStruct)
	if !ok {
		return nil
	}
	defer func() {
		if recover() != nil {
			keys = nil
		}
	}()
	return w.WriteOnlyFields()
}

func marshaled(f reflect.StructField) bool { return f.IsExported() || f.Anonymous }

func inlined(f reflect.StructField, v reflect.Value) (reflect.Value, bool) {
	if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); !f.Anonymous || name != "" {
		return reflect.Value{}, false
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	return v, v.Kind() == reflect.Struct
}

func jsonKey(f reflect.StructField) (string, bool) {
	if !f.IsExported() {
		return "", false
	}
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	switch name {
	case "-":
		return "", false
	case "":
		return f.Name, true
	}
	return name, true
}

func zeroJSON(raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case bool:
		return !v
	case float64:
		return v == 0
	}
	return false
}

func remarshal(raw json.RawMessage, v any, changed bool) (json.RawMessage, bool) {
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(v)
	if err != nil {
		return raw, false
	}
	return out, true
}
