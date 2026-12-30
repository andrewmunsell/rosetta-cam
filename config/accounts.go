package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Embed these fields in each account-based adapter's YAML. The host resolves
// paths only. The adapter owns the secret format, authentication and storage.
type AccountFiles struct {
	StateDir          string `yaml:"stateDir"`
	EncryptionKeyFile string `yaml:"encryptionKeyFile"`
	CredentialsFile   string `yaml:"credentialsFile"`
}

// Keep a single registry per document so adapters cannot share keys or put
// secrets in any account's writable state directory.
type accountPaths struct {
	base  string
	files []AccountFiles
}

func (p *accountPaths) add(f AccountFiles) (AccountFiles, error) {
	resolve := func(path string) string {
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		return filepath.Join(p.base, path)
	}
	if strings.TrimSpace(f.StateDir) == "" || strings.TrimSpace(f.EncryptionKeyFile) == "" {
		return f, fmt.Errorf("stateDir and encryptionKeyFile are required")
	}
	f.StateDir, f.EncryptionKeyFile = resolve(f.StateDir), resolve(f.EncryptionKeyFile)
	if f.CredentialsFile != "" {
		if strings.TrimSpace(f.CredentialsFile) == "" {
			return f, fmt.Errorf("credentialsFile must be a file path")
		}
		f.CredentialsFile = resolve(f.CredentialsFile)
	}
	for _, other := range p.files {
		if other.StateDir == f.StateDir || other.EncryptionKeyFile == f.EncryptionKeyFile ||
			f.CredentialsFile != "" && other.CredentialsFile == f.CredentialsFile {
			return f, fmt.Errorf("use separate stateDir, encryptionKeyFile and credentialsFile paths per account")
		}
	}
	p.files = append(p.files, f)
	for _, other := range p.files {
		if f.CredentialsFile == other.EncryptionKeyFile || other.CredentialsFile == f.EncryptionKeyFile ||
			inside(other.StateDir, f.EncryptionKeyFile) || inside(other.StateDir, f.CredentialsFile) ||
			inside(f.StateDir, other.EncryptionKeyFile) || inside(f.StateDir, other.CredentialsFile) {
			return f, fmt.Errorf("mount distinct secret files outside account state directories")
		}
	}
	return f, nil
}

func inside(dir, path string) bool {
	if path == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err != nil || filepath.IsLocal(rel)
}
