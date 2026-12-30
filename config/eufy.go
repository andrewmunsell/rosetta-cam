package config

import (
	"fmt"
	"regexp"
	"slices"

	rc "rosettacam"
	"rosettacam/adapters/camera/eufy"
)

type adapters struct {
	Eufy struct {
		Accounts map[string]struct {
			Country      string `yaml:"country"`
			AccountFiles `yaml:",inline"`
		} `yaml:"accounts"`
	} `yaml:"eufy"`
}

var countryCode = regexp.MustCompile("^[A-Z]{2}$")

func (d document) bindEufy(paths *accountPaths, plan *Plan) error {
	accounts := make(map[string]eufy.Account)
	for id, conf := range d.Adapters.Eufy.Accounts {
		if !rc.ValidID(id) || !countryCode.MatchString(conf.Country) {
			return fmt.Errorf("adapters.eufy.accounts.%s: require a valid ID and two-letter uppercase country", id)
		}
		files, err := paths.add(conf.AccountFiles)
		if err != nil {
			return fmt.Errorf("adapters.eufy.accounts.%s: %w", id, err)
		}
		accounts[id] = eufy.Account{
			Name: id, Country: conf.Country, StateDir: files.StateDir,
			EncryptionKeyFile: files.EncryptionKeyFile, CredentialsFile: files.CredentialsFile,
			DevicesFile: files.DevicesFile, DeviceIDs: make(map[string]string),
		}
	}
	for id, c := range d.Cameras {
		if c.Type != "eufy" {
			if c.Account != "" || c.Device != "" || c.DeviceID != nil || c.LiveVideo != nil || c.FollowLiveView != nil {
				return fmt.Errorf("cameras.%s: account, device, deviceId, liveVideo and followLiveView require type eufy", id)
			}
			continue
		}
		a, ok := accounts[c.Account]
		if !ok || !rc.ValidID(c.Device) || slices.Contains(a.Devices, c.Device) {
			return fmt.Errorf("cameras.%s: expected a configured Eufy account and unique device alias", id)
		}
		if c.Codec != "" || c.Latency != 0 || c.Interval != 0 || c.SelfWakeOnly {
			return fmt.Errorf("cameras.%s: codec, latency, interval and selfWakeOnly are simulator settings", id)
		}
		a.Devices = append(a.Devices, c.Device)
		if c.DeviceID != nil {
			a.DeviceIDs[c.Device] = *c.DeviceID
		}
		live := c.LiveVideo != nil && *c.LiveVideo
		if live {
			a.LiveDevices = append(a.LiveDevices, c.Device)
		}
		if c.FollowLiveView != nil && *c.FollowLiveView {
			if !live {
				return fmt.Errorf("cameras.%s.followLiveView requires liveVideo: true", id)
			}
			a.FollowDevices = append(a.FollowDevices, c.Device)
		}
		accounts[c.Account] = a
	}
	pairers := make(map[string]Pairer)
	bound := make(map[string]map[string]rc.CameraAdapter)
	for name, a := range accounts {
		if err := validateMapping(a.CredentialsFile, a.DevicesFile, a.DeviceIDs, a.Devices); err != nil {
			return fmt.Errorf("adapters.eufy.accounts.%s: %w", name, err)
		}
		pairers[name] = a
		if len(a.Devices) > 0 {
			bound[name] = a.Bind()
		}
	}
	if len(pairers) > 0 {
		plan.Pairers["eufy"] = pairers
	}
	for id, c := range d.Cameras {
		if c.Type == "eufy" {
			plan.Config.Cameras[id] = rc.Camera{Group: c.Group, Adapter: bound[c.Account][c.Device]}
		}
	}
	return nil
}
