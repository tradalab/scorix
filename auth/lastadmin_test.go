package auth

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/memory"
	"github.com/tradalab/scorix/auth/internal/web"
)

type slowDirectory struct{ *memory.Users }

func (s slowDirectory) Get(ctx context.Context, id string) (identity.User, error) {
	time.Sleep(time.Millisecond)
	return s.Users.Get(ctx, id)
}

func TestTwoAdminsRemovedAtOnceLeaveOneAdmin(t *testing.T) {
	ctx := context.Background()
	teams := memory.NewTeams()
	acc := &web.Accounts{Directory: slowDirectory{memory.NewUsers()}, Stores: identity.Stores{Teams: teams, Bindings: teams}, AdminRole: "admin"}
	var ids []string
	for _, login := range []string{"root", "ana"} {
		usr, err := acc.Create(ctx, identity.User{Login: login}, strongPassword, []string{"admin"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, usr.ID)
	}
	changes := map[string]func(id string) error{
		"disable": func(id string) error {
			_, err := acc.Update(ctx, id, web.UserChange{Disabled: new(true)})
			return err
		},
		"demote": func(id string) error {
			usr, err := acc.Directory.Get(ctx, id)
			if err != nil {
				return err
			}
			_, err = acc.SetRoles(ctx, usr, nil)
			return err
		},
	}
	restore := func() {
		for _, id := range ids {
			if _, err := acc.Update(ctx, id, web.UserChange{Disabled: new(false), Roles: &[]string{"admin"}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, change := range changes {
		for range 10 {
			errs := make([]error, len(ids))
			var wg sync.WaitGroup
			for i, id := range ids {
				wg.Go(func() { errs[i] = change(id) })
			}
			wg.Wait()
			refused := 0
			for _, err := range errs {
				switch {
				case errors.Is(err, ErrLastAdmin):
					refused++
				case err != nil:
					t.Fatalf("%s: %v", name, err)
				}
			}
			if refused != 1 {
				t.Fatalf("%s of both admins at once: %d of 2 refused, want 1", name, refused)
			}
			restore()
		}
	}
}
