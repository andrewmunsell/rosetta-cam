package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	rc "rosettacam"
	"rosettacam/adapters/camera/eufy"
)

type adapters struct {
	Eufy struct {
		Accounts map[string]struct {
			Country           string `yaml:"country"`
			StateDir          string `yaml:"stateDir"`
			EncryptionKeyFile string `yaml:"encryptionKeyFile"`
		} `yaml:"accounts"`
	} `yaml:"eufy"`
}

var countryCode = regexp.MustCompile("^[A-Z]{2}$")

func (d document) eufyAccounts(base string) (map[string]eufy.Account, error) {
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(base, p)
	}
	accounts := make(map[string]eufy.Account)
	for id, conf := range d.Adapters.Eufy.Accounts {
		if !rc.ValidID(id) || !countryCode.MatchString(conf.Country) ||
			strings.TrimSpace(conf.StateDir) == "" || strings.TrimSpace(conf.EncryptionKeyFile) == "" {
			return nil, fmt.Errorf("adapters.eufy.accounts.%s: require a valid ID, two-letter uppercase country, stateDir and encryptionKeyFile", id)
		}
		a := eufy.Account{Name: id, Country: conf.Country, StateDir: resolve(conf.StateDir), EncryptionKeyFile: resolve(conf.EncryptionKeyFile)}
		for _, prev := range accounts {
			if prev.StateDir == a.StateDir || prev.EncryptionKeyFile == a.EncryptionKeyFile {
				return nil, fmt.Errorf("adapters.eufy.accounts.%s: use a separate stateDir and encryptionKeyFile per account", id)
			}
		}
		accounts[id] = a
	}
	for _, account := range accounts {
		for _, other := range accounts {
			rel, err := filepath.Rel(other.StateDir, account.EncryptionKeyFile)
			if err != nil || rel == "." || filepath.IsLocal(rel) {
				return nil, fmt.Errorf("adapters.eufy.accounts.%s: mount encryptionKeyFile outside account state directories", account.Name)
			}
		}
	}
	for id, c := range d.Cameras {
		if c.Type != "eufy" {
			if c.Account != "" || c.Device != "" || c.LiveVideo != nil || c.FollowLiveView != nil {
				return nil, fmt.Errorf("cameras.%s: account, device, liveVideo and followLiveView require type eufy", id)
			}
			continue
		}
		a, ok := accounts[c.Account]
		if !ok || !rc.ValidID(c.Device) || slices.Contains(a.Devices, c.Device) {
			return nil, fmt.Errorf("cameras.%s: expected a configured Eufy account and unique device alias", id)
		}
		if c.Codec != "" || c.Latency != 0 || c.Interval != 0 || c.SelfWakeOnly {
			return nil, fmt.Errorf("cameras.%s: codec, latency, interval and selfWakeOnly are simulator settings", id)
		}
		a.Devices = append(a.Devices, c.Device)
		live := c.LiveVideo != nil && *c.LiveVideo
		if live {
			a.LiveDevices = append(a.LiveDevices, c.Device)
		}
		if c.FollowLiveView != nil && *c.FollowLiveView {
			if !live {
				return nil, fmt.Errorf("cameras.%s.followLiveView requires liveVideo: true", id)
			}
			a.FollowDevices = append(a.FollowDevices, c.Device)
		}
		accounts[c.Account] = a
	}
	return accounts, nil
}
