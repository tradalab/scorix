package kernel

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/tradalab/scorix/fault"
)

// ResourceBatchPolicy decides permission on many resources at once; allowed[i] answers rs[i].
// An error refuses the whole listing.
type ResourceBatchPolicy interface {
	AllowMany(ctx context.Context, p Principal, permission string, rs []Resource) (allowed []bool, err error)
}

const defaultElementField = "id"

// ElementField is the element field a post-filtered listing reads ids from: ListKey when set,
// Resource.Field when Resource names the ResourceList type itself, else "id".
func (r Rule) ElementField() string {
	if r.ListKey != "" {
		return r.ListKey
	}
	if r.Resource.Type != "" && r.Resource.Type == r.ResourceList && r.Resource.Field != "" {
		return r.Resource.Field
	}
	return defaultElementField
}

// PostFilter drops from res, a proto message or a pointer to a struct, the elements p may not see
// when AdmitRequest left a FilterCheck in ctx and FilterInHandler is off. It filters the first list
// whose elements carry ElementField, so a page may come back shorter than asked.
func (r Rule) PostFilter(ctx context.Context, p Principal, pol Policy, res any) error {
	f, ok := FilterFrom(ctx)
	if r.ResourceList == "" || r.FilterInHandler || !ok || f.Kind != FilterCheck {
		return nil
	}
	if err := beyondAbilities(ctx, r.Permission); err != nil {
		return err
	}
	field := r.ElementField()
	var l list
	var err error
	if msg, isProto := res.(proto.Message); isProto {
		l, err = protoList(msg, field)
	} else {
		l, err = structList(res, field)
	}
	if err != nil {
		return fault.Errorf(fault.CodeInternal, "the %s listing cannot be checked after the read: %v", r.ResourceList, err)
	}
	if l == nil || l.Len() == 0 {
		return nil
	}
	rs := make([]Resource, l.Len())
	for i := range rs {
		rs[i] = Resource{Type: r.ResourceList, ID: l.ID(i)}
	}
	allowed, err := r.allowMany(ctx, p, pol, rs)
	if err != nil {
		return err
	}
	l.Keep(allowed)
	return nil
}

func (r Rule) allowMany(ctx context.Context, p Principal, pol Policy, rs []Resource) ([]bool, error) {
	switch pol := pol.(type) {
	case ResourceBatchPolicy:
		allowed, err := pol.AllowMany(ctx, p, r.Permission, rs)
		if err != nil {
			return nil, r.refusal(err)
		}
		if len(allowed) != len(rs) {
			return nil, fault.Errorf(fault.CodeInternal, "the policy answered %d of %d %s resources", len(allowed), len(rs), r.ResourceList)
		}
		return allowed, nil
	case ResourcePolicy:
		allowed := make([]bool, len(rs))
		for i, res := range rs {
			err := pol.AllowOn(ctx, p, r.Permission, res)
			switch fault.CodeOf(err) {
			case "":
				if err != nil {
					return nil, r.refusal(err)
				}
				allowed[i] = true
			case fault.CodeDenied, fault.CodeNotFound:
			default:
				return nil, err
			}
		}
		return allowed, nil
	}
	return nil, fault.Errorf(fault.CodeInternal, "the %s listing needs a check per resource and the policy decides on none", r.ResourceList)
}

type list interface {
	Len() int
	ID(i int) string
	Keep(allowed []bool)
}

func protoList(msg proto.Message, field string) (list, error) {
	m := msg.ProtoReflect()
	if !m.IsValid() {
		return nil, nil
	}
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if !fd.IsList() || fd.Kind() != protoreflect.MessageKind || !scalarIn(fd.Message(), field) {
			continue
		}
		return protoElems{m.Mutable(fd).List(), field}, nil
	}
	return nil, fmt.Errorf("%s has no repeated message with a field %s", m.Descriptor().FullName(), field)
}

func scalarIn(md protoreflect.MessageDescriptor, name string) bool {
	fd := md.Fields().ByName(protoreflect.Name(name))
	if fd == nil {
		fd = md.Fields().ByJSONName(name)
	}
	return fd != nil && !fd.IsList() && !fd.IsMap() && fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind
}

type protoElems struct {
	l     protoreflect.List
	field string
}

func (e protoElems) Len() int { return e.l.Len() }

func (e protoElems) ID(i int) string {
	id, _ := ProtoFields(e.l.Get(i).Message().Interface()).Field(e.field)
	return id
}

func (e protoElems) Keep(allowed []bool) {
	n := 0
	for i, ok := range allowed {
		if ok {
			e.l.Set(n, e.l.Get(i))
			n++
		}
	}
	e.l.Truncate(n)
}

func structList(res any, field string) (list, error) {
	v := reflect.ValueOf(res)
	if !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil, nil
	}
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("the response is a %T, not a proto message or a pointer to a struct", res)
	}
	v = v.Elem()
	for i := 0; i < v.NumField(); i++ {
		sf := v.Type().Field(i)
		if !sf.IsExported() || sf.Type.Kind() != reflect.Slice {
			continue
		}
		elem := sf.Type.Elem()
		if elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if elem.Kind() != reflect.Struct {
			continue
		}
		if idx, ok := structField(elem, field); ok {
			return &structElems{v.Field(i), idx}, nil
		}
	}
	return nil, fmt.Errorf("%T has no list of structs with a field %s", res, field)
}

func structField(t reflect.Type, name string) (int, bool) {
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if tag != name && (tag != "" || !strings.EqualFold(sf.Name, name)) {
			continue
		}
		switch sf.Type.Kind() {
		case reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			return i, true
		}
	}
	return 0, false
}

type structElems struct {
	s     reflect.Value
	field int
}

func (e *structElems) Len() int { return e.s.Len() }

func (e *structElems) ID(i int) string {
	el := e.s.Index(i)
	if el.Kind() == reflect.Pointer {
		if el.IsNil() {
			return ""
		}
		el = el.Elem()
	}
	f := el.Field(e.field)
	switch f.Kind() {
	case reflect.String:
		return f.String()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(f.Uint(), 10)
	default:
		return strconv.FormatInt(f.Int(), 10)
	}
}

func (e *structElems) Keep(allowed []bool) {
	n := 0
	for i, ok := range allowed {
		if ok {
			e.s.Index(n).Set(e.s.Index(i))
			n++
		}
	}
	e.s.SetLen(n)
}
