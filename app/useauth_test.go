package app

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/tradalab/scorix/internal/ipc"
	"github.com/tradalab/scorix/kernel"
)

type commandAuth struct {
	fakeAuth
	name string
}

func (c *commandAuth) Attach(a *App, h AuthHost) error {
	a.Command(c.name, func(context.Context, json.RawMessage, ipc.Stream) (any, error) { return c.name, nil })
	a.Rule(c.name, kernel.Rule{Permission: PermUsersManage})
	return c.fakeAuth.Attach(a, h)
}

func TestASecondUseAuthClosesTheFirstAndDropsItsCommands(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	first := &commandAuth{name: "sys:auth:first"}
	second := &commandAuth{name: "sys:auth:second"}
	a.UseAuth(first)
	if !a.reg.Has("sys:auth:first") {
		t.Fatal("the first Auth's command was not registered")
	}
	a.UseAuth(second)
	if !first.closed {
		t.Fatal("the replaced Auth was not closed")
	}
	if a.reg.Has("sys:auth:first") || a.ruleOf("sys:auth:first").Permission != "" {
		t.Fatal("the replaced Auth's command or rule lingers")
	}
	if !a.reg.Has("sys:auth:second") || a.ruleOf("sys:auth:second").Permission != PermUsersManage {
		t.Fatal("the new Auth's command or rule is missing")
	}
	a.UseAuth(second)
	if second.closed {
		t.Fatal("using the same Auth again closed it")
	}
}

func TestUseAuthAfterTheAppStartedIsRefused(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.startModules(); err != nil {
		t.Fatal(err)
	}
	defer a.stopModules()
	late := &fakeAuth{}
	defer func() {
		if recover() == nil {
			t.Fatal("UseAuth after start did not refuse")
		}
		if a.auth == Auth(late) || late.closed {
			t.Fatal("a refused UseAuth still changed the Auth")
		}
	}()
	a.UseAuth(late)
}

type rpcAuth struct {
	fakeAuth
	prefix string
}

func (c *rpcAuth) Attach(a *App, h AuthHost) error {
	a.RPC(c.prefix+"raw", Unary, func(context.Context, ipc.RawStream) error { return nil })
	RegisterUnary(a, c.prefix+"unary", func(context.Context, *struct{}) (*struct{}, error) { return nil, nil })
	RegisterServerStream(a, c.prefix+"stream", func(context.Context, *struct{}, Sink[struct{}]) error { return nil })
	RegisterDuplex(a, c.prefix+"duplex", func(context.Context, *Stream[struct{}, struct{}]) error { return nil })
	return c.fakeAuth.Attach(a, h)
}

func TestAReplacedAuthLeavesNoRpcItRegistered(t *testing.T) {
	a, err := New(Options{URL: "scorix://app/index.html"})
	if err != nil {
		t.Fatal(err)
	}
	a.UseAuth(&rpcAuth{prefix: "sys:auth:first:"})
	a.UseAuth(&rpcAuth{prefix: "sys:auth:second:"})
	for _, kind := range []string{"raw", "unary", "stream", "duplex"} {
		if a.reg.Has("sys:auth:first:" + kind) {
			t.Errorf("the replaced Auth's %s rpc lingers", kind)
		}
		if !a.reg.Has("sys:auth:second:" + kind) {
			t.Errorf("the new Auth's %s rpc is missing", kind)
		}
	}
}
