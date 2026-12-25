package runner

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestKeygenMacOSCertWritesAP12ThatOpens(t *testing.T) {
	if !hasTool("openssl") {
		t.Skip("openssl not installed")
	}
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "sign.p12")
	var stdout bytes.Buffer
	res, err := KeygenMacOSCert(context.Background(), KeygenMacOSCertOptions{Dir: dir, Name: "Acme Code Signing", Years: 1, Out: out, Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	if res.Identity != "Acme Code Signing" || len(res.SHA1) != 40 || res.P12 != out {
		t.Fatalf("result = %+v", res)
	}
	if fi, err := os.Stat(out); err != nil || (fi.Mode().Perm()&0o077 != 0 && runtime.GOOS != "windows") {
		t.Fatalf("p12 %v mode %v, want 0600", err, fi)
	}
	_, pw, ok := strings.Cut(strings.TrimSpace(stdout.String()), "MACOS_CERT_PW=")
	if !ok || pw == "" || strings.Contains(stdout.String(), "P12_B64") {
		t.Fatalf("with --out only the password is printed, got %q", stdout.String())
	}

	cmd := exec.Command("openssl", "pkcs12", "-in", out, "-nokeys", "-passin", "env:PW")
	cmd.Env = append(os.Environ(), "PW="+pw)
	pemOut, err := cmd.Output()
	if err != nil {
		t.Fatalf("openssl cannot open the p12 with the printed password: %v", err)
	}
	cert := parseFirstCert(t, pemOut)
	if cert.Subject.CommonName != "Acme Code Signing" || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageCodeSigning || cert.IsCA {
		t.Fatalf("cert = CN %q EKU %v CA %v", cert.Subject.CommonName, cert.ExtKeyUsage, cert.IsCA)
	}
}

func TestKeygenMacOSCertRefusesAnAppleLookingName(t *testing.T) {
	for _, name := range []string{"Developer ID Application: Acme (T)", "Apple Development: x"} {
		if _, err := KeygenMacOSCert(context.Background(), KeygenMacOSCertOptions{Dir: t.TempDir(), Name: name, Stdout: &bytes.Buffer{}}); err == nil {
			t.Errorf("%q must be refused", name)
		}
	}
}

func parseFirstCert(t *testing.T, pemData []byte) *x509.Certificate {
	t.Helper()
	i := bytes.Index(pemData, []byte("-----BEGIN CERTIFICATE-----"))
	if i < 0 {
		t.Fatalf("no certificate in %q", pemData)
	}
	block, _ := pem.Decode(pemData[i:])
	if block == nil {
		t.Fatal("bad pem")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}
