package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

const (
	aptPublicKeyPath = "installer/linux/apt.asc"
	updateKeyEnv     = "SCORIX_UPDATE_PRIVATE_KEY"
	macCertEnv       = "MACOS_CERT_P12_B64"
	macCertPWEnv     = "MACOS_CERT_PW"
	macIdentityEnv   = "MACOS_SIGN_IDENTITY"
)

// InitKeys reports the signing keys `scorix init` made. The private halves are files in Dir, each
// named after the CI secret it fills; their values are never printed.
type InitKeys struct {
	Dir     string   `json:"dir"`
	Secrets []string `json:"secrets"`
	Skipped []string `json:"skipped,omitempty"`

	updaterPublic string
	aptPublic     []byte
}

func addInitIdentity(ctx context.Context, opt InitOptions, root string, data map[string]string, res *InitResult) error {
	res.UpgradeCode = uuid.NewString()
	data["UpgradeCode"] = res.UpgradeCode
	if opt.NoKeys {
		return nil
	}
	dir, err := initKeysDir(opt.KeysDir, root, opt.Name, res.UpgradeCode)
	if err != nil {
		return fmt.Errorf("signing keys: %w. Pass --keys-dir, or --no-keys to make them later with `scorix keygen`", err)
	}
	hasApt := fileExists(filepath.Join(root, filepath.FromSlash(aptPublicKeyPath)))
	if res.Keys, err = makeInitKeys(ctx, dir, opt.Name, !hasApt); err != nil {
		return fmt.Errorf("signing keys: %w", err)
	}
	data["UpdaterPublicKey"] = res.Keys.updaterPublic
	if hasApt || res.Keys.aptPublic != nil {
		data["AptPublicKey"] = aptPublicKeyPath
	}
	return nil
}

func initKeysDir(base, root, name, upgradeCode string) (string, error) {
	if base == "" {
		cfg, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(cfg, "scorix", "keys")
	}
	base, err := filepath.Abs(base)
	if err != nil {
		return "", err
	}
	name = strings.NewReplacer("/", "-", `\`, "-", ":", "-").Replace(name)
	dir := filepath.Join(base, name+"-"+strings.SplitN(upgradeCode, "-", 2)[0])
	return dir, refuseInsideRepo(root, dir)
}

func makeInitKeys(ctx context.Context, dir, app string, wantApt bool) (*InitKeys, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	k := &InitKeys{Dir: dir}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := k.keep(updateKeyEnv, base64.StdEncoding.EncodeToString(priv)); err != nil {
		return nil, err
	}
	k.updaterPublic = base64.StdEncoding.EncodeToString(pub)

	if !wantApt {
		k.Skipped = append(k.Skipped, "the apt key: "+aptPublicKeyPath+" already exists and was left as it is")
	} else if aptPub, aptPriv, err := newAptKey(ctx, app); err != nil {
		k.Skipped = append(k.Skipped, fmt.Sprintf("the apt key: %v. Later: `scorix keygen apt`", err))
	} else {
		if err := k.keep(aptKeyEnv, string(aptPriv)); err != nil {
			return nil, err
		}
		k.aptPublic = aptPub
	}

	identity := app + " Code Signing"
	p12, password, err := newMacCert(ctx, identity)
	if err != nil {
		k.Skipped = append(k.Skipped, fmt.Sprintf("the macOS certificate: %v. Later: `scorix keygen macos-cert`", err))
		return k, nil
	}
	for _, s := range [][2]string{{macCertEnv, base64.StdEncoding.EncodeToString(p12)}, {macCertPWEnv, password}, {macIdentityEnv, identity}} {
		if err := k.keep(s[0], s[1]); err != nil {
			return nil, err
		}
	}
	return k, nil
}

func (k *InitKeys) keep(secret, value string) error {
	if err := writeNewFile(filepath.Join(k.Dir, secret), []byte(value), 0o600); err != nil {
		return err
	}
	k.Secrets = append(k.Secrets, secret)
	return nil
}

func newAptKey(ctx context.Context, app string) (pub, priv []byte, err error) {
	if !hasTool("gpg") || !hasTool("gpgv") {
		return nil, nil, errors.New("gpg and gpgv are needed")
	}
	pub, priv, _, err = gpgSigningKey(ctx, app+" apt (scorix)")
	if err != nil {
		return nil, nil, err
	}
	return pub, priv, aptSelfTest(ctx, priv, pub)
}

func newMacCert(ctx context.Context, identity string) (p12 []byte, password string, err error) {
	if err := refuseAppleName(identity); err != nil {
		return nil, "", err
	}
	if !hasTool("openssl") {
		return nil, "", errors.New("openssl is needed")
	}
	key, der, err := selfSignedCodeSigningCert(identity, 10)
	if err != nil {
		return nil, "", err
	}
	if password, err = randomPassword(); err != nil {
		return nil, "", err
	}
	p12, err = exportP12(ctx, key, der, identity, password)
	return p12, password, err
}

func (k *InitKeys) writeAptPublic(root string) error {
	if k == nil || k.aptPublic == nil {
		return nil
	}
	return writeNewFile(filepath.Join(root, filepath.FromSlash(aptPublicKeyPath)), k.aptPublic, 0o644)
}

func (k *InitKeys) print(w io.Writer) {
	if k == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "==> Private signing keys of this app are in %s\n", k.Dir)
	for _, s := range k.Secrets {
		_, _ = fmt.Fprintf(w, "    %s\n", s)
	}
	for _, s := range k.Skipped {
		_, _ = fmt.Fprintf(w, "    not made: %s\n", s)
	}
	_, _ = fmt.Fprintln(w, `    Each file is the value of the CI secret it is named after. Copy the folder to the team's
    password manager: once the updater or apt key is lost, installed copies never update again.`)
}
