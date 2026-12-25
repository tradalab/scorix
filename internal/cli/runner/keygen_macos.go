package runner

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// KeygenMacOSCertOptions drives `scorix keygen macos-cert`.
type KeygenMacOSCertOptions struct {
	Dir    string
	Name   string // certificate common name; default "<app> Code Signing"
	Years  int    // validity; default 10
	Out    string // .p12 file outside any repository; default: print base64
	Stdout io.Writer
}

// KeygenMacOSCertResult reports what `scorix keygen macos-cert` made. The p12
// and its password go to Stdout or Out, never into the JSON document.
type KeygenMacOSCertResult struct {
	Identity string    `json:"identity"`
	SHA1     string    `json:"sha1"`
	NotAfter time.Time `json:"not_after"`
	P12      string    `json:"p12"`
}

// KeygenMacOSCert creates a self-signed code signing certificate for apps with
// no Apple Developer ID. Gatekeeper treats it like an ad-hoc signature - "Open
// Anyway" once - but it stays the same from build to build, so the designated
// requirement does too: screen recording, notification and keychain grants
// survive updates, and the updater can refuse a build signed by anyone else.
//
// The p12 uses SHA-1/3DES, the only encryption `security import` on every
// supported macOS reads.
func KeygenMacOSCert(ctx context.Context, opt KeygenMacOSCertOptions) (*KeygenMacOSCertResult, error) {
	if opt.Stdout == nil {
		opt.Stdout = os.Stdout
	}
	root, err := filepath.Abs(orDefault(opt.Dir, "."))
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(opt.Name)
	if name == "" {
		app := ""
		if meta, err := loadAppMetadata(root); err == nil {
			app = meta.App.Name
		}
		if app == "" {
			if cfg, err := loadOptionalProjectConfig(filepath.Join(root, "scorix.yaml")); err == nil && cfg != nil {
				app = cfg.Name
			}
		}
		if strings.TrimSpace(app) == "" {
			return nil, errors.New("no app name in scorix.yaml to build the certificate name from; pass --name")
		}
		name = strings.TrimSpace(app) + " Code Signing"
	}
	if err := refuseAppleName(name); err != nil {
		return nil, err
	}
	years := opt.Years
	if years <= 0 {
		years = 10
	}
	var outPath string
	if opt.Out != "" {
		if outPath, err = filepath.Abs(opt.Out); err != nil {
			return nil, err
		}
		if err := refuseInsideRepo(root, outPath); err != nil {
			return nil, err
		}
		if fileExists(outPath) {
			return nil, fmt.Errorf("%s already exists; pick another --out", outPath)
		}
	}
	if !hasTool("openssl") {
		return nil, errors.New("keygen macos-cert: openssl is needed to write the .p12")
	}

	key, certDER, err := selfSignedCodeSigningCert(name, years)
	if err != nil {
		return nil, err
	}
	password, err := randomPassword()
	if err != nil {
		return nil, err
	}
	p12, err := exportP12(ctx, key, certDER, name, password)
	if err != nil {
		return nil, err
	}

	cert, _ := x509.ParseCertificate(certDER)
	sum := sha1.Sum(certDER)
	res := &KeygenMacOSCertResult{Identity: name, SHA1: strings.ToUpper(hex.EncodeToString(sum[:])), NotAfter: cert.NotAfter, P12: "stdout"}
	if outPath != "" {
		if err := writeNewFile(outPath, p12, 0o600); err != nil {
			return nil, fmt.Errorf("write the .p12: %w", err)
		}
		res.P12 = outPath
	} else {
		fmt.Fprintf(opt.Stdout, "MACOS_CERT_P12_B64=%s\n", base64.StdEncoding.EncodeToString(p12))
	}
	fmt.Fprintf(opt.Stdout, "MACOS_CERT_PW=%s\n", password)
	return res, nil
}

// PrintKeygenMacOSCertNextSteps says what the CLI cannot do for the user.
func PrintKeygenMacOSCertNextSteps(w io.Writer, res *KeygenMacOSCertResult) {
	where, deleteHint := "printed above as MACOS_CERT_P12_B64", ", then clear the terminal"
	if res.P12 != "stdout" {
		where, deleteHint = "in "+res.P12+" (base64 it for the secret)", ", then delete the file"
	}
	fmt.Fprintf(w, `==> self-signed code signing certificate %q
    SHA-1 %s, valid until %s

The certificate is %s; its password is printed above as MACOS_CERT_PW.
  1. add the GitHub Actions secrets of the repository that runs the release:
       MACOS_CERT_P12_B64, MACOS_CERT_PW, and MACOS_SIGN_IDENTITY=%s
  2. in scorix.yaml set package.sign.macos.mode: self-signed and identity_env:
     MACOS_SIGN_IDENTITY (auto with enabled: true reads such a name the same way)
  3. keep a copy in the team's password manager%s
Every build signed with it counts as the same app; a new certificate makes the next
update ask for permissions again, and the updater refuses it over the old one.
`, res.Identity, res.SHA1, res.NotAfter.Format("2006-01-02"), where, res.Identity, deleteHint)
}

func refuseAppleName(name string) error {
	if strings.HasPrefix(name, "Developer ID") || strings.HasPrefix(name, "Apple ") {
		return fmt.Errorf("the name %q would pass for an Apple certificate; pick a name of your own with --name", name)
	}
	return nil
}

func selfSignedCodeSigningCert(name string, years int) (*rsa.PrivateKey, []byte, error) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(years, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	return key, der, nil
}

func randomPassword() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// exportP12 bundles key and certificate with openssl. The password travels in
// the environment, never on a command line another process can read.
func exportP12(ctx context.Context, key *rsa.PrivateKey, certDER []byte, name, password string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "scorix-macos-cert-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	keyPath, certPath, p12Path := filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pem"), filepath.Join(dir, "cert.p12")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0o600); err != nil {
		return nil, err
	}
	env := append(os.Environ(), "SCORIX_P12_PW="+password)
	export := exec.CommandContext(ctx, "openssl", "pkcs12", "-export",
		"-inkey", keyPath, "-in", certPath, "-name", name, "-out", p12Path,
		"-passout", "env:SCORIX_P12_PW",
		"-certpbe", "PBE-SHA1-3DES", "-keypbe", "PBE-SHA1-3DES", "-macalg", "sha1")
	export.Env = env
	if out, err := export.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("openssl pkcs12 -export: %w\n%s", err, out)
	}
	// Read it back the way an importer would, so a p12 that cannot be opened
	// never reaches a secret.
	check := exec.CommandContext(ctx, "openssl", "pkcs12", "-in", p12Path, "-noout", "-passin", "env:SCORIX_P12_PW")
	check.Env = env
	if out, err := check.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("the new .p12 does not open: %w\n%s", err, out)
	}
	return os.ReadFile(p12Path)
}
