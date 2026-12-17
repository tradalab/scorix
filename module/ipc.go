package module

import (
	"context"
	"encoding/json"
	"fmt"
)

// Core is the IPC backend a module talks to; plain types keep it
// transport-agnostic. needs is the handler's permission, empty meaning ungated:
// passed in rather than parsed out of name, because a topic says which module
// answers, not what the answer does.
type Core interface {
	Register(name string, needs Permission, access Access, exec func(ctx context.Context, data json.RawMessage) (any, error))
	Invoke(ctx context.Context, name string, data json.RawMessage) (json.RawMessage, error)
	Emit(ctx context.Context, name string, data json.RawMessage) error
}

// Handlers are namespaced "mod:<module>:<name>", e.g. JS scorix.invoke("mod:sqlx:Query", payload).
type ModuleIPC struct {
	moduleName string
	core       Core
}

func NewModuleIPC(name string, core Core) *ModuleIPC {
	return &ModuleIPC{moduleName: name, core: core}
}

func (m *ModuleIPC) topic(name string) string {
	return fmt.Sprintf("mod:%s:%s", m.moduleName, name)
}

func (m *ModuleIPC) Handle(name string, needs Permission, access Access, exec func(context.Context, json.RawMessage) (any, error)) {
	m.core.Register(m.topic(name), needs, access, exec)
}

// Access is who may call one handler, decided per caller where needs is decided per app.
// Permission must be held by the caller's role and credential; Readonly marks a call that
// changes nothing; AtDevice admits only the person at this device, by window or command line.
type Access struct {
	Permission string
	Readonly   bool
	AtDevice   bool
}

func (m *ModuleIPC) Invoke(ctx context.Context, name string, payload any) (json.RawMessage, error) {
	data, _ := json.Marshal(payload)
	return m.core.Invoke(ctx, name, data)
}

// JS: scorix.on("mod:<module>:<name>", handler)
func (m *ModuleIPC) EmitEvent(ctx context.Context, name string, payload any) error {
	data, _ := json.Marshal(payload)
	return m.core.Emit(ctx, m.topic(name), data)
}
