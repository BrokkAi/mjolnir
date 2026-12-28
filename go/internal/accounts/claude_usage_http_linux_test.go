package accounts

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestClaudeDiskRootsLinuxOverrides(t *testing.T) {
	gen := func(name string) *x509.Certificate {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		template := &x509.Certificate{
			Subject:   pkix.Name{CommonName: name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	configuredFileCert := gen("configured-file")
	configuredDirCert := gen("configured-dir")
	defaultFileFirst := gen("default-file-first")
	defaultFileSecond := gen("default-file-second")
	defaultDirA := gen("default-dir-a")
	defaultDirB := gen("default-dir-b")

	dir := t.TempDir()
	write := func(path string, cert *x509.Certificate) string {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pool := func(certs ...*x509.Certificate) *x509.CertPool {
		p := x509.NewCertPool()
		for _, cert := range certs {
			p.AddCert(cert)
		}
		return p
	}

	configuredFile := write(filepath.Join(dir, "configured", "ca.pem"), configuredFileCert)
	configuredDir := filepath.Join(dir, "configured-dir")
	write(filepath.Join(configuredDir, "ca.pem"), configuredDirCert)

	defaultFiles := []string{
		filepath.Join(dir, "missing-file.pem"),
		write(filepath.Join(dir, "default-file-first.pem"), defaultFileFirst),
		write(filepath.Join(dir, "default-file-second.pem"), defaultFileSecond),
	}
	defaultDirs := []string{
		filepath.Join(dir, "missing-dir"),
		filepath.Dir(write(filepath.Join(dir, "default-dir-a", "ca.pem"), defaultDirA)),
		filepath.Dir(write(filepath.Join(dir, "default-dir-b", "ca.pem"), defaultDirB)),
	}

	for _, tc := range []struct {
		name string
		file string
		dirs string
		want *x509.CertPool
	}{
		{"file only preserves default dirs", configuredFile, "", pool(configuredFileCert, defaultDirA, defaultDirB)},
		{"dirs only preserves first readable default file", "", configuredDir, pool(configuredDirCert, defaultFileFirst)},
		{"file and dirs exclude defaults", configuredFile, configuredDir, pool(configuredFileCert, configuredDirCert)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := claudeDiskRoots(tc.file, tc.dirs, defaultFiles, defaultDirs)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(tc.want) {
				t.Error("trust pool differs from the expected file and directory certificates")
			}
		})
	}
}
