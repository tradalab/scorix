package password

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrBreached is a password found in a set of breached passwords (ASVS 5.0 6.2.12).
var ErrBreached = errors.New("password: found in a known data breach")

// Breaches tells whether a password appears in a set of breached passwords.
type Breaches interface {
	Breached(ctx context.Context, pw string) (bool, error)
}

// HIBPRange is the Pwned Passwords range endpoint; the first five hex digits of the SHA-1 follow.
const HIBPRange = "https://api.pwnedpasswords.com/range/"

const (
	hibpTimeout  = 2 * time.Second
	hibpMaxBytes = 1 << 20
)

// HIBP asks the Pwned Passwords range API with k-anonymity: only the first five hex digits of
// the password's SHA-1 leave the process, with Add-Padding so the reply size tells nothing.
// URL is HIBPRange when empty; each call gives up after 2 seconds.
type HIBP struct {
	URL    string
	Client *http.Client
}

// Breached reports whether pw is in the Pwned Passwords set; an unreachable service is an error.
func (h HIBP) Breached(ctx context.Context, pw string) (bool, error) {
	sum := sha1.Sum([]byte(pw))
	digest := strings.ToUpper(hex.EncodeToString(sum[:]))
	prefix, suffix := digest[:5], digest[5:]
	base := h.URL
	if base == "" {
		base = HIBPRange
	}
	ctx, cancel := context.WithTimeout(ctx, hibpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+prefix, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Add-Padding", "true")
	req.Header.Set("User-Agent", "scorix")
	client := h.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("password: breach check: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("password: breach check: the range API answered %s", res.Status)
	}
	sc := bufio.NewScanner(io.LimitReader(res.Body, hibpMaxBytes))
	for sc.Scan() {
		got, count, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if ok && strings.EqualFold(got, suffix) && count != "0" {
			return true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, fmt.Errorf("password: breach check: %w", err)
	}
	return false, nil
}
