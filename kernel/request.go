package kernel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Resource is the thing a call acts on, such as {Type: "document", ID: "42"}.
type Resource struct {
	Type string
	ID   string
}

// Fields reads the top-level scalar fields of a call's request by name; ok is false for a
// field the request does not carry or one that is a list, map or message.
type Fields interface {
	Field(name string) (string, bool)
}

type requestKey struct{}

// WithRequest gives the gate of a call the request it carries, before the call is admitted.
func WithRequest(ctx context.Context, f Fields) context.Context {
	return context.WithValue(ctx, requestKey{}, f)
}

// RequestFrom is false when the transport had no request at admit time, such as a client stream.
func RequestFrom(ctx context.Context) (Fields, bool) {
	f, ok := ctx.Value(requestKey{}).(Fields)
	return f, ok && f != nil
}

// ProtoFields reads msg by proto name or json_name; a declared scalar field reads its value,
// zero when unset. Integers are base 10, enums their value name, bytes standard base64.
func ProtoFields(msg proto.Message) Fields { return protoFields{msg} }

type protoFields struct{ msg proto.Message }

func (p protoFields) Field(name string) (string, bool) {
	if p.msg == nil {
		return "", false
	}
	m := p.msg.ProtoReflect()
	fields := m.Descriptor().Fields()
	fd := fields.ByName(protoreflect.Name(name))
	if fd == nil {
		fd = fields.ByJSONName(name)
	}
	if fd == nil || fd.IsList() || fd.IsMap() || fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
		return "", false
	}
	v := m.Get(fd)
	switch fd.Kind() {
	case protoreflect.StringKind:
		return v.String(), true
	case protoreflect.BoolKind:
		return strconv.FormatBool(v.Bool()), true
	case protoreflect.EnumKind:
		if ev := fd.Enum().Values().ByNumber(v.Enum()); ev != nil {
			return string(ev.Name()), true
		}
		return strconv.FormatInt(int64(v.Enum()), 10), true
	case protoreflect.BytesKind:
		return base64.StdEncoding.EncodeToString(v.Bytes()), true
	case protoreflect.FloatKind:
		return strconv.FormatFloat(v.Float(), 'g', -1, 32), true
	case protoreflect.DoubleKind:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64), true
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(v.Uint(), 10), true
	default:
		return strconv.FormatInt(v.Int(), 10), true
	}
}

// JSONFields reads a JSON object request by key as encoding/json fills a struct: the last key
// equal to name under case folding wins. A string reads unquoted, a number as written, a bool as
// true or false; null and non-objects read nothing.
func JSONFields(data json.RawMessage) Fields {
	return &jsonFields{data: data}
}

type jsonFields struct {
	data json.RawMessage
	once sync.Once
	keys []string
	vals []json.RawMessage
}

func (j *jsonFields) parse() {
	dec := json.NewDecoder(bytes.NewReader(j.data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return
	}
	for dec.More() {
		t, err := dec.Token()
		key, isKey := t.(string)
		var v json.RawMessage
		if err != nil || !isKey || dec.Decode(&v) != nil {
			j.keys, j.vals = nil, nil
			return
		}
		j.keys, j.vals = append(j.keys, key), append(j.vals, v)
	}
}

func (j *jsonFields) Field(name string) (string, bool) {
	j.once.Do(j.parse)
	var raw json.RawMessage
	for i, k := range j.keys {
		if strings.EqualFold(k, name) {
			raw = j.vals[i]
		}
	}
	if len(raw) == 0 {
		return "", false
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", false
		}
		return s, true
	case 't', 'f':
		return string(raw), true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return string(raw), true
	}
	return "", false
}
