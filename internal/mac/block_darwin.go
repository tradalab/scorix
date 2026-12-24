//go:build darwin && !ios

package mac

import (
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// A block is a C struct with a function pointer at a fixed offset. The layout is
// libclosure's Block_literal_1; Go lays these fields out identically on 64-bit
// (8 + 4 + 4 + 8 + 8), so the struct can be handed to Objective-C as is.
type blockLiteral struct {
	isa        uintptr
	flags      int32
	reserved   int32
	invoke     uintptr
	descriptor *blockDescriptor
}

// Without BLOCK_HAS_COPY_DISPOSE the signature follows size directly.
type blockDescriptor struct {
	reserved  uintptr
	size      uintptr
	signature *byte
}

const (
	// BLOCK_IS_GLOBAL. A global block captures nothing, so the runtime never
	// copies or disposes it and no copy/dispose helpers belong in the descriptor.
	blockIsGlobal int32 = 1 << 28
	// BLOCK_HAS_SIGNATURE: what _Block_signature, NSInvocation and the XPC
	// bridge read to call a block they did not create.
	blockHasSignature int32 = 1 << 30
)

var (
	blockOnce  sync.Once
	globalIsa  uintptr
	blockErr   error
	blockMu    sync.Mutex
	liveBlocks []*blockLiteral // see below: these must outlive the call
	liveSigs   [][]byte        // the C strings the descriptors point at
)

// BoolEncoding is BOOL's type encoding on this architecture.
func BoolEncoding() string {
	if runtime.GOARCH == "arm64" {
		return "B"
	}
	return "c"
}

func initBlocks() error {
	blockOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_GLOBAL|purego.RTLD_NOW)
		if err != nil {
			blockErr = err
			return
		}
		globalIsa, blockErr = purego.Dlsym(lib, "_NSConcreteGlobalBlock")
	})
	return blockErr
}

// NewBlock wraps fn as an Objective-C block and returns its address. fn must
// take the block pointer as its first argument, then the block's own arguments.
//
// The returned block is never freed: a completion handler outlives the call that
// received it, so nothing here can know when the last reference dies. Every
// caller creates its block once per process - do not call this in a loop.
//
// signature is the block's Objective-C type encoding, e.g. "v@?@@" for
// void (^)(id, id); BOOL is "B" on arm64 and "c" on amd64 (see BoolEncoding).
// Leave it empty only for a block nothing will introspect.
func NewBlock(fn interface{}, signature ...string) (uintptr, error) {
	if err := initBlocks(); err != nil {
		return 0, err
	}
	b := &blockLiteral{
		isa:    globalIsa,
		flags:  blockIsGlobal,
		invoke: purego.NewCallback(fn),
	}
	b.descriptor = &blockDescriptor{size: unsafe.Sizeof(blockLiteral{})}
	if len(signature) > 0 && signature[0] != "" {
		sig := append([]byte(signature[0]), 0)
		b.descriptor.signature = &sig[0]
		b.flags |= blockHasSignature
		blockMu.Lock()
		liveSigs = append(liveSigs, sig)
		blockMu.Unlock()
	}
	// Pinned in a package var, not just kept on the stack: Objective-C holds the
	// pointer past this return, and Go's collector must not reclaim it.
	blockMu.Lock()
	liveBlocks = append(liveBlocks, b)
	blockMu.Unlock()
	return uintptr(unsafe.Pointer(b)), nil
}

// CallBlock invokes a block the system handed in (a completion or decision
// handler) with integer-class arguments. It does nothing for a NULL block or one
// whose invoke slot is empty: calling through either is a jump to address zero.
func CallBlock(block uintptr, args ...uintptr) {
	if block == 0 {
		return
	}
	// invoke sits at offset 16: isa 0, flags 8, reserved 12.
	invoke := *(*uintptr)(unsafe.Pointer(block + 16))
	if invoke == 0 {
		return
	}
	purego.SyscallN(invoke, append([]uintptr{block}, args...)...)
}

// InvokeBlockUint is the shape of the presentation-options handler AppKit hands
// to a notification delegate.
func InvokeBlockUint(block uintptr, arg uint64) { CallBlock(block, uintptr(arg)) }

// InvokeVoidBlock is the shape of a delegate completion handler.
func InvokeVoidBlock(block uintptr) { CallBlock(block) }
