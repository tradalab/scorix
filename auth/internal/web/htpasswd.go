package web

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
)

// ErrReadOnly is a change asked of a store that cannot be changed from the app.
var ErrReadOnly = errors.New("web: the htpasswd file is read-only; edit the file instead")

// Basic is a read-only identity.UserStore and CredentialStore over an htpasswd file: lines of
// "name:hash" or "name:hash:group+group", the hash bcrypt or argon2id. The file is read on every
// lookup, so an edit needs no restart. SetPassword is dropped; failure counts stay in RAM.
type Basic struct {
	File     string
	throttle *memory.Users
}

var (
	_ identity.UserStore       = (*Basic)(nil)
	_ identity.CredentialStore = (*Basic)(nil)
)

// NewBasic checks that file can be read.
func NewBasic(file string) (*Basic, error) {
	b := &Basic{File: file, throttle: memory.NewUsers()}
	if _, err := b.entries(); err != nil {
		return nil, err
	}
	return b, nil
}

type entry struct {
	name, hash string
	groups     []string
}

func (b *Basic) entries() ([]entry, error) {
	raw, err := os.ReadFile(b.File)
	if err != nil {
		return nil, fmt.Errorf("web: SCORIX_WEB_HTPASSWD: %w", err)
	}
	var out []entry
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) < 2 || parts[0] == "" {
			continue
		}
		e := entry{name: parts[0], hash: parts[1]}
		if len(parts) == 3 && parts[2] != "" {
			e.groups = strings.Split(parts[2], "+")
		}
		out = append(out, e)
	}
	return out, nil
}

func (b *Basic) find(name string) (entry, error) {
	all, err := b.entries()
	if err != nil {
		return entry{}, err
	}
	for _, e := range all {
		if e.name == name {
			return e, nil
		}
	}
	return entry{}, identity.ErrNoUser
}

func (e entry) user() identity.User {
	return identity.User{ID: e.name, Login: e.name, Kind: identity.Person, Source: "htpasswd"}
}

func (b *Basic) Get(_ context.Context, id string) (identity.User, error) {
	e, err := b.find(id)
	if err != nil {
		return identity.User{}, err
	}
	return e.user(), nil
}

func (b *Basic) ByLogin(ctx context.Context, login string) (identity.User, error) {
	return b.Get(ctx, login)
}

// GroupsOf is the groups the file lists for user id.
func (b *Basic) GroupsOf(_ context.Context, id string) ([]string, error) {
	e, err := b.find(id)
	if err != nil {
		return nil, err
	}
	return e.groups, nil
}

func (b *Basic) BySource(context.Context, string, string) (identity.User, error) {
	return identity.User{}, identity.ErrNoUser
}

func (b *Basic) List(_ context.Context, q identity.UserQuery) ([]identity.User, string, error) {
	after, err := q.After()
	if err != nil {
		return nil, "", err
	}
	all, err := b.entries()
	if err != nil {
		return nil, "", err
	}
	sort.Slice(all, func(i, j int) bool { return all[i].name < all[j].name })
	out := []identity.User{}
	for _, e := range all {
		if e.name <= after || (q.Disabled != nil && *q.Disabled) || !strings.HasPrefix(e.name, q.Prefix) {
			continue
		}
		out = append(out, e.user())
	}
	limit := q.PageLimit()
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	return out, identity.CursorAfter(out[limit-1].Login), nil
}

func (b *Basic) Count(context.Context) (int, error) {
	all, err := b.entries()
	return len(all), err
}

func (b *Basic) Create(context.Context, identity.User) error { return ErrReadOnly }

func (b *Basic) Update(context.Context, identity.User) error { return ErrReadOnly }

func (b *Basic) Edit(context.Context, string, func(*identity.User) error) (identity.User, error) {
	return identity.User{}, ErrReadOnly
}

func (b *Basic) Delete(context.Context, string) error { return ErrReadOnly }

func (b *Basic) Link(context.Context, string, string, string) error { return ErrReadOnly }

func (b *Basic) Unlink(context.Context, string, string) error { return ErrReadOnly }

func (b *Basic) Password(_ context.Context, userID string) (string, error) {
	e, err := b.find(userID)
	if err != nil {
		return "", err
	}
	return e.hash, nil
}

func (b *Basic) SetPassword(context.Context, string, string) error { return nil }

func (b *Basic) Throttle(ctx context.Context, key string) (identity.Throttle, error) {
	return b.throttle.Throttle(ctx, key)
}

func (b *Basic) Fail(ctx context.Context, key string, at time.Time) error {
	return b.throttle.Fail(ctx, key, at)
}

func (b *Basic) Clear(ctx context.Context, key string) error {
	return b.throttle.Clear(ctx, key)
}
