package validate

import (
	"fmt"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/tradalab/scorix/idl/scorixpb"
)

type protoField struct {
	fd    protoreflect.FieldDescriptor
	rules Rules
	inner bool
}

var plans sync.Map

func ruled(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool) bool {
	if seen[md.FullName()] {
		return false
	}
	seen[md.FullName()] = true
	for i := range md.Fields().Len() {
		fd := md.Fields().Get(i)
		if !rulesOf(fd).Zero() {
			return true
		}
		if m := messageOf(fd); m != nil && ruled(m, seen) {
			return true
		}
	}
	return false
}

func messageOf(fd protoreflect.FieldDescriptor) protoreflect.MessageDescriptor {
	if fd.IsMap() {
		fd = fd.MapValue()
	}
	return fd.Message()
}

func rulesOf(fd protoreflect.FieldDescriptor) Rules {
	opts := fd.Options()
	if opts == nil {
		return Rules{}
	}
	f, _ := proto.GetExtension(opts, scorixpb.E_Field).(*scorixpb.Field)
	return Of(f)
}

func planOf(md protoreflect.MessageDescriptor) []protoField {
	if p, ok := plans.Load(md); ok {
		return p.([]protoField)
	}
	var plan []protoField
	for i := range md.Fields().Len() {
		fd := md.Fields().Get(i)
		f := protoField{fd: fd, rules: rulesOf(fd)}
		if m := messageOf(fd); m != nil {
			f.inner = ruled(m, map[protoreflect.FullName]bool{})
		}
		if f.inner || !f.rules.Zero() {
			plan = append(plan, f)
		}
	}
	plans.Store(md, plan)
	return plan
}

// Message is nil when msg keeps every rule its proto declares, else a fault.CodeInvalid error naming
// up to 20 broken ones. A nil or ruleless message passes at the cost of a map lookup.
func Message(msg proto.Message) error {
	if msg == nil || !msg.ProtoReflect().IsValid() {
		return nil
	}
	var r report
	r.message("", msg.ProtoReflect())
	return r.err()
}

func (r *report) message(path string, m protoreflect.Message) {
	for _, f := range planOf(m.Descriptor()) {
		if r.full() {
			return
		}
		name, v := path+f.fd.JSONName(), m.Get(f.fd)
		switch {
		case f.fd.IsMap():
			r.items(name, f.rules, v.Map().Len())
			if f.inner {
				v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
					r.message(name+"[*].", e.Message())
					return !r.full()
				})
			}
		case f.fd.IsList():
			r.items(name, f.rules, v.List().Len())
			for i := 0; i < v.List().Len() && !r.full(); i++ {
				at := fmt.Sprintf("%s[%d]", name, i)
				if f.fd.Message() == nil {
					r.value(at, f.rules, plain(v.List().Get(i)))
				} else if f.inner {
					r.message(at+".", v.List().Get(i).Message())
				}
			}
		case !m.Has(f.fd) && (f.fd.HasPresence() || f.fd.Kind() == protoreflect.EnumKind):
			if f.rules.Required {
				r.missing(name)
			}
		case f.fd.Message() != nil:
			r.message(name+".", v.Message())
		default:
			r.single(name, f.rules, plain(v))
		}
	}
}

func plain(v protoreflect.Value) any {
	switch x := v.Interface().(type) {
	case int32:
		return int64(x)
	case uint32:
		return uint64(x)
	case float32:
		return float64(x)
	case protoreflect.EnumNumber:
		return nil
	default:
		return x
	}
}
