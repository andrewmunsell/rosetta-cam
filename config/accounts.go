package config

import (
	"fmt"
	"path/filepath"
	"strings"
)

// DeviceRef is shared by account-backed camera sections. Device is a
// local alias. DeviceID optionally binds that alias to a vendor identifier.
type DeviceRef struct {
	Account  string  `yaml:"account"`
	Device   string  `yaml:"device"`
	DeviceID *string `yaml:"deviceId"`
}

// Embed these fields in each account-based adapter's YAML. The host resolves
// paths only. The adapter owns the secret format, authentication and storage.
type AccountFiles struct {
	StateDir          string `yaml:"stateDir"`
	EncryptionKeyFile string `yaml:"encryptionKeyFile"`
	CredentialsFile   string `yaml:"credentialsFile"`
	DevicesFile       string `yaml:"devicesFile"`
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
	for _, path := range []*string{&f.CredentialsFile, &f.DevicesFile} {
		if *path == "" {
			continue
		}
		if strings.TrimSpace(*path) == "" {
			return f, fmt.Errorf("credentialsFile and devicesFile must be file paths when specified")
		}
		*path = resolve(*path)
	}
	seen := make(map[string]bool)
	for _, path := range f.paths() {
		if path == "" {
			continue
		}
		if seen[path] || inside(f.StateDir, path) {
			return f, fmt.Errorf("mount distinct account files outside state directories")
		}
		seen[path] = true
	}
	for _, other := range p.files {
		if other.StateDir == f.StateDir {
			return f, fmt.Errorf("use a separate stateDir per account")
		}
		for _, path := range other.paths() {
			if seen[path] || inside(f.StateDir, path) {
				return f, fmt.Errorf("use separate account files outside state directories")
			}
		}
		for path := range seen {
			if inside(other.StateDir, path) {
				return f, fmt.Errorf("mount account files outside state directories")
			}
		}
	}
	p.files = append(p.files, f)
	return f, nil
}

func (f AccountFiles) paths() []string {
	return []string{f.EncryptionKeyFile, f.CredentialsFile, f.DevicesFile}
}

// An account can take its alias map from camera configuration or a mounted
// document. Never merge partial mappings or guess a device from list order.
func validateMapping(devicesFile string, ids map[string]string, aliases []string) error {
	if devicesFile != "" && len(ids) > 0 {
		return fmt.Errorf("choose either devicesFile or per-camera deviceId")
	}
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	for _, alias := range aliases {
		id := ids[alias]
		if id == "" || strings.TrimSpace(id) != id || seen[id] {
			return fmt.Errorf("supply a distinct non-empty deviceId on every camera in this account")
		}
		seen[id] = true
	}
	return nil
}

func inside(dir, path string) bool {
	if path == "" {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err != nil || filepath.IsLocal(rel)
}
