package virtualcam

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func exampleConfig() Config {
	return Config{AdvertisedHost: "192.0.2.10", Username: "viewer", PasswordFile: "mounted.password"}
}

func TestValidateSleepClock(t *testing.T) {
	t.Setenv("TZ", "America/Los_Angeles")
	t.Setenv("ROSETTA_CAM_DATETIME_FORMAT", "%Q")
	if _, err := New("yard", exampleConfig()); err == nil || !strings.Contains(err.Error(), "ROSETTA_CAM_DATETIME_FORMAT") {
		t.Fatalf("expected invalid time format error, got %v", err)
	}
}

func TestIdentityAndRoutes(t *testing.T) {
	cfg := exampleConfig()
	a, err := New("yard", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if a.DeviceURL() != "http://192.0.2.10:8080/onvif/device_service" || a.StreamURL() != "rtsp://192.0.2.10:8554/yard" || a.cfg.ListenHost != "127.0.0.1" {
		t.Fatalf("incorrect defaults: %+v", a.cfg)
	}
	if mac, err := net.ParseMAC(a.mac); err != nil || mac[0]&3 != 2 || len(a.uuid) != 36 || a.uuid[14] != '8' {
		t.Fatalf("invalid device identity %s, %s", a.uuid, a.mac)
	}
	cfg.Name, cfg.PasswordFile = "Yard & Garden", "new.password"
	cfg.ListenHost, cfg.AdvertisedHost = "0.0.0.0", "192.0.2.11"
	cfg.AdvertisedONVIFPort, cfg.AdvertisedRTSPPort = 80, 554
	cfg.ONVIFPort, cfg.RTSPPort = 8081, 8555
	b, err := New("yard", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Conflicts(b) || a.uuid != b.uuid || a.mac != b.mac || b.DeviceURL() != "http://192.0.2.11:80/onvif/device_service" || b.StreamURL() != "rtsp://192.0.2.11:554/yard" {
		t.Fatal("identity must survive password, name and port changes")
	}
	c, err := New("gate", cfg)
	if err != nil || a.Conflicts(c) || a.uuid == c.uuid || a.mac == c.mac {
		t.Fatalf("second camera should be independent: %v", err)
	}
	cfg.ONVIFPort = a.cfg.RTSPPort
	d, err := New("gate", cfg)
	if err != nil || !a.Conflicts(d) {
		t.Fatal("accepted overlapping listen ports")
	}
	cfg.ONVIFPort = 8081
	cfg.AdvertisedHost, cfg.AdvertisedRTSPPort = a.cfg.AdvertisedHost, a.cfg.ONVIFPort
	e, err := New("gate", cfg)
	if err != nil || !a.Conflicts(e) {
		t.Fatal("accepted overlapping external ports")
	}
}

func TestInvalidDevice(t *testing.T) {
	for _, change := range []func(*Config){
		func(c *Config) { c.AdvertisedHost = "" },
		func(c *Config) { c.AdvertisedHost = "0.0.0.0" },
		func(c *Config) { c.AdvertisedHost = "224.0.0.1" },
		func(c *Config) { c.ListenHost = "hostname:80" },
		func(c *Config) { c.Username = "invalid:name" },
		func(c *Config) { c.Name = "a\nb" },
		func(c *Config) { c.Identity = "../test" },
		func(c *Config) { c.PasswordFile = "" },
		func(c *Config) { c.ONVIFPort = 8554 },
		func(c *Config) { c.AdvertisedRTSPPort = 8080 },
		func(c *Config) { c.RTSPPort = -1 },
		func(c *Config) { c.AdvertisedONVIFPort = 65536 },
		func(c *Config) { c.Video.Width = 999 },
	} {
		cfg := exampleConfig()
		change(&cfg)
		if _, err := New("yard", cfg); err == nil {
			t.Errorf("accepted %+v", cfg)
		}
	}
}

func TestSecretFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	if _, err := password(path); err == nil {
		t.Fatal("missing file")
	}
	for _, value := range []string{"", "short", "testtesttest\nsecond", "testtesttest ", strings.Repeat("x", 257), strings.Repeat("y", 1024)} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if v, err := password(path); err == nil || v != "" || value != "" && strings.Contains(err.Error(), value) {
			t.Fatal("invalid password accepted or exposed")
		}
	}
	for _, suffix := range []string{"", "\n", "\r\n"} {
		want := strings.Repeat("abc=", 64)
		if err := os.WriteFile(path, []byte(want+suffix), 0600); err != nil {
			t.Fatal(err)
		}
		if v, err := password(path); err != nil || v != want {
			t.Fatal("valid password rejected")
		}
	}
}
