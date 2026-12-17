package identity

import "time"

// Inactive is what keeps a user due for disabling: past ExpiresAt at Now when Expired, else a
// person whose Idle is before IdleBefore.
type Inactive struct {
	Now        time.Time
	Expired    bool
	IdleBefore time.Time
}

// Holds reports whether u is enabled and still due under c.
func (c Inactive) Holds(u User) bool {
	switch {
	case u.Disabled:
		return false
	case c.Expired:
		return u.Expired(c.Now)
	}
	return u.Kind != Service && u.Idle().Before(c.IdleBefore)
}
