package redact

import (
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/tradalab/scorix/idl/scorixpb"
)

var writeOnlies, hiders sync.Map

// WriteOnly reports whether fd is marked (scorix.v1.field) write_only.
func WriteOnly(fd protoreflect.FieldDescriptor) bool {
	if w, ok := writeOnlies.Load(fd); ok {
		return w.(bool)
	}
	w := false
	if opts := fd.Options(); opts != nil {
		if f, ok := proto.GetExtension(opts, scorixpb.E_Field).(*scorixpb.Field); ok {
			w = f.GetWriteOnly()
		}
	}
	writeOnlies.Store(fd, w)
	return w
}

// Response is msg as a response may carry it: a copy with every write_only field cleared,
// through nested messages, lists, maps and an Any of a known type; msg itself when its type
// can hold none. msg is never changed.
func Response(msg proto.Message) proto.Message {
	if msg == nil || !msg.ProtoReflect().IsValid() || !mayHide(msg.ProtoReflect().Descriptor()) {
		return msg
	}
	out := proto.Clone(msg)
	hide(out.ProtoReflect())
	return out
}

// SetFields is the json names of msg's own write_only fields that hold a value; read it
// before Response clears them.
func SetFields(msg proto.Message) []string {
	if msg == nil || !msg.ProtoReflect().IsValid() {
		return nil
	}
	var names []string
	m := msg.ProtoReflect()
	m.Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if WriteOnly(fd) {
			names = append(names, fd.JSONName())
		}
		return true
	})
	slices.Sort(names)
	return names
}

// Keep fills each write_only field incoming leaves empty with stored's value, through
// singular nested messages, so an update that does not resend a secret keeps it.
// It does nothing when the two are not the same message type.
func Keep(stored, incoming proto.Message) {
	if stored == nil || incoming == nil {
		return
	}
	s, in := stored.ProtoReflect(), incoming.ProtoReflect()
	if !s.IsValid() || !in.IsValid() || s.Descriptor().FullName() != in.Descriptor().FullName() {
		return
	}
	keep(s, in)
}

func keep(s, in protoreflect.Message) {
	fields := in.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		switch {
		case WriteOnly(fd):
			if !in.Has(fd) && s.Has(fd) {
				v := s.Get(fd)
				if fd.Kind() == protoreflect.BytesKind && !fd.IsList() && !fd.IsMap() {
					v = protoreflect.ValueOfBytes(slices.Clone(v.Bytes()))
				}
				in.Set(fd, v)
			}
		case fd.Kind() == protoreflect.MessageKind && !fd.IsList() && !fd.IsMap():
			if in.Has(fd) && s.Has(fd) {
				keep(s.Get(fd).Message(), in.Mutable(fd).Message())
			}
		}
	}
}

// KeepString sets *incoming to stored when it is empty, the Keep of a plain Go model field.
func KeepString(incoming *string, stored string) {
	if incoming != nil && *incoming == "" {
		*incoming = stored
	}
}

func hide(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if WriteOnly(fd) {
			m.Clear(fd)
			return true
		}
		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() == protoreflect.MessageKind {
				v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
					hide(e.Message())
					return true
				})
			}
		case fd.Kind() != protoreflect.MessageKind:
		case fd.IsList():
			l := v.List()
			for i := 0; i < l.Len(); i++ {
				hide(l.Get(i).Message())
			}
		case fd.Message().FullName() == anyName:
			hideAny(v.Message())
		default:
			hide(v.Message())
		}
		return true
	})
}

func hideAny(a protoreflect.Message) {
	box, ok := a.Interface().(*anypb.Any)
	if !ok {
		return
	}
	inner, err := box.UnmarshalNew()
	if err != nil || !mayHide(inner.ProtoReflect().Descriptor()) {
		return
	}
	hide(inner.ProtoReflect())
	_ = box.MarshalFrom(inner)
}

func mayHide(md protoreflect.MessageDescriptor) bool {
	if h, ok := hiders.Load(md); ok {
		return h.(bool)
	}
	h := reaches(md, map[protoreflect.FullName]bool{})
	hiders.Store(md, h)
	return h
}

func reaches(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool) bool {
	if md.FullName() == anyName {
		return true
	}
	if seen[md.FullName()] {
		return false
	}
	seen[md.FullName()] = true
	fields := md.Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if WriteOnly(fd) {
			return true
		}
		if fd.IsMap() {
			fd = fd.MapValue()
		}
		if fd.Kind() == protoreflect.MessageKind && reaches(fd.Message(), seen) {
			return true
		}
	}
	return false
}

// WriteOnlyStruct is a plain Go result type, such as the types `scorix generate` writes, that lists
// the JSON keys of its write_only fields on a value receiver. IPC drops those keys from a reply.
type WriteOnlyStruct interface{ WriteOnlyFields() []string }
