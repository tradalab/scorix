package auth

import (
	"fmt"
	"strings"

	"github.com/tradalab/scorix/auth/identity"
	"github.com/tradalab/scorix/auth/identity/backend"
)

func sharedReady(b backend.Backend) error {
	if !b.Shared {
		return nil
	}
	var missing []string
	if b.Stores.Serial == nil {
		missing = append(missing, "Stores.Serial")
	}
	if b.Stores.Pending == nil {
		missing = append(missing, "Stores.Pending")
	}
	if b.Jobs == nil {
		missing = append(missing, "Jobs")
	}
	if b.Bus == nil {
		missing = append(missing, "Bus")
	}
	if _, ok := b.Accounts.(identity.ThrottleHolder); b.Accounts != nil && !ok {
		missing = append(missing, "an Accounts that holds throttles")
	}
	if len(missing) > 0 {
		return fmt.Errorf("a store shared by several processes needs %s, or two replicas race on the same change", strings.Join(missing, ", "))
	}
	return nil
}
