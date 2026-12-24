//go:build darwin && !ios

package mac

import (
	"testing"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// The macOS 14 launch crash: a class registered with a protocol the runtime does
// not have carried a NULL in its protocol list, and the first conformance check
// AppKit ran on it read protocol->flags at 0x44. A protocol no image defines
// reproduces that on every macOS version.
func TestAClassWithAMissingProtocolSurvivesAConformanceCheck(t *testing.T) {
	mustInit(t)
	c, err := DefineClass("ScorixTestMissingProtocol", objc.GetClass("NSObject"),
		[]string{"ScorixNoSuchProtocol", "NSObject"}, nil)
	if err != nil {
		t.Fatalf("DefineClass: %v", err)
	}
	obj := objc.ID(c).Send(Sel("new"))
	defer obj.Send(Sel("release"))
	if objc.Send[uint64](obj, Sel("conformsToProtocol:"), objc.GetProtocol("NSCopying"))&1 == 1 {
		t.Fatal("conforms to NSCopying, which it never declared")
	}
	if objc.Send[uint64](obj, Sel("conformsToProtocol:"), objc.GetProtocol("NSObject"))&1 == 0 {
		t.Fatal("the protocol that exists was dropped too")
	}
}

func TestProtocolsLeavesOutWhatTheRuntimeLacks(t *testing.T) {
	mustInit(t)
	ps := Protocols("NSObject", "ScorixNoSuchProtocol", "NSCopying")
	if len(ps) != 2 {
		t.Fatalf("got %d protocols, want 2", len(ps))
	}
	for _, p := range ps {
		if p == nil {
			t.Fatal("a nil protocol got through")
		}
	}
}

func TestDefineClassIsIdempotentAndRefusesAMissingSuperclass(t *testing.T) {
	mustInit(t)
	a, err := DefineClass("ScorixTestTwice", objc.GetClass("NSObject"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := DefineClass("ScorixTestTwice", objc.GetClass("NSObject"), nil, nil)
	if err != nil || a != b {
		t.Fatalf("second define = %v, %v; want the same class", b, err)
	}
	if _, err := DefineClass("ScorixTestOrphan", 0, nil, nil); err == nil {
		t.Fatal("a zero superclass must be an error")
	}
}

func TestNSStringNeverAnswersNil(t *testing.T) {
	mustInit(t)
	cut := string([]byte("Tạo")[:2]) // "T" and half of "ạ"
	for _, s := range []string{"", "plain", cut} {
		if NSString(s) == 0 {
			t.Fatalf("NSString(%q) is nil", s)
		}
	}
}

func TestIsKindAndResponds(t *testing.T) {
	mustInit(t)
	s := NSString("x")
	if !IsKind(s, "NSString") || IsKind(s, "NSNumber") || IsKind(0, "NSString") {
		t.Fatal("IsKind")
	}
	if !Responds(s, "length") || Responds(s, "scorixNoSuchSelector") {
		t.Fatal("Responds")
	}
}

// The override must reach the superclass's implementation, not itself, even
// after something has swapped the object's isa for a KVO subclass.
func TestSendSuperStartsAtTheNamedClass(t *testing.T) {
	mustInit(t)
	calls := 0
	c, err := DefineClass("ScorixTestSuper", objc.GetClass("NSObject"), nil, []objc.MethodDef{{
		Cmd: Sel("isEqual:"),
		Fn: func(self objc.ID, cmd objc.SEL, other objc.ID) bool {
			// No t.Fatal here: Goexit with Objective-C frames on the stack crashes
			// the process instead of failing the test. The count is checked after.
			calls++
			if calls > 3 {
				return false
			}
			return SendSuper(self, objc.GetClass("NSObject"), cmd, other)&1 == 1
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	obj := objc.ID(c).Send(Sel("new"))
	defer obj.Send(Sel("release"))
	// Observing a key installs the dynamic NSKVONotifying_ subclass.
	obj.Send(Sel("addObserver:forKeyPath:options:context:"), obj, NSString("description"), uint64(0), uintptr(0))
	defer obj.Send(Sel("removeObserver:forKeyPath:"), obj, NSString("description"))
	if objc.Send[uint64](obj, Sel("isEqual:"), obj)&1 != 1 || calls != 1 {
		t.Fatalf("isEqual: self = false or called %d times", calls)
	}
}

func TestBlockSignatureIsReadable(t *testing.T) {
	mustInit(t)
	block, err := NewBlock(func(uintptr, uintptr, uintptr) uintptr { return 0 }, "v@?@@")
	if err != nil {
		t.Fatal(err)
	}
	lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW)
	if err != nil {
		t.Fatal(err)
	}
	var blockSignature func(uintptr) uintptr
	purego.RegisterLibFunc(&blockSignature, lib, "_Block_signature")
	p := blockSignature(block)
	if p == 0 {
		t.Fatal("_Block_signature is NULL")
	}
	var n int
	for *(*byte)(unsafe.Pointer(p + uintptr(n))) != 0 {
		n++
	}
	if got := string(unsafe.Slice((*byte)(unsafe.Pointer(p)), n)); got != "v@?@@" {
		t.Fatalf("signature = %q", got)
	}
}

func TestCallBlockIgnoresNull(t *testing.T) {
	CallBlock(0)
	CallBlock(0, 1, 2)
}

func TestCachedSendMatchesObjcSend(t *testing.T) {
	if err := Init(); err != nil {
		t.Skip(err)
	}
	arr := Class("NSMutableArray").Send(Sel("array"))
	arr.Send(Sel("addObject:"), NSString("a"))
	arr.Send(Sel("addObject:"), NSString("b"))
	for i := 0; i < 3; i++ { // the second call takes the cached binding
		if got := Send[uint64](arr, Sel("count")); got != 2 {
			t.Fatalf("count = %d", got)
		}
	}
	if GoString(Send[objc.ID](arr, Sel("objectAtIndex:"), uint64(1))) != "b" {
		t.Fatal("objectAtIndex:")
	}
	if Send[uint64](arr, Sel("containsObject:"), NSString("a"))&1 != 1 {
		t.Fatal("containsObject:")
	}
}
