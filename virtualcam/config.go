// Package virtualcam exposes a passive recorder binding as one ONVIF device
// with a continuous H.264 stream. Use a separate binding for each camera.
package virtualcam

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"unicode"

	rc "rosettacam"
	"rosettacam/internal/media"
)

// Video fixes the output for the entire lifetime of the device.
type Video = media.Config

// Acceleration selects the media worker backend.
type Acceleration = media.Acceleration

// Limiter caps concurrent live transcodes across a set of virtual cameras.
type Limiter = media.Limiter

func NewLimiter(n int) (*Limiter, error) { return media.NewLimiter(n) }

// Config contains no credentials other than a username and secret file path.
// The advertised address is independent of the bind address for Docker NAT.
type Config struct {
	Limiter             *Limiter     `yaml:"-"`
	Acceleration        Acceleration `yaml:"-"`
	Name                string       `yaml:"name"`
	Identity            string       `yaml:"identity"`
	ListenHost          string       `yaml:"listenHost"`
	AdvertisedHost      string       `yaml:"advertisedHost"`
	ONVIFPort           int          `yaml:"onvifPort"`
	RTSPPort            int          `yaml:"rtspPort"`
	AdvertisedONVIFPort int          `yaml:"advertisedOnvifPort"`
	AdvertisedRTSPPort  int          `yaml:"advertisedRtspPort"`
	DiscoveryInterface  string       `yaml:"discoveryInterface"`
	Username            string       `yaml:"username"`
	PasswordFile        string       `yaml:"passwordFile"`
	Video               Video        `yaml:"video"`
}

// Device is a single-use RecorderAdapter. It never requests a wake.
type Device struct {
	camera    string
	cfg       Config
	uuid, mac string
	ready     chan struct{}
}

func New(camera string, cfg Config) (*Device, error) {
	if cfg.Name == "" {
		cfg.Name = camera
	}
	if cfg.Identity == "" {
		cfg.Identity = camera
	}
	if !rc.ValidID(camera) || !rc.ValidID(cfg.Identity) {
		return nil, fmt.Errorf("invalid camera or identity")
	}
	if len(cfg.Name) > 96 || strings.TrimSpace(cfg.Name) == "" || strings.IndexFunc(cfg.Name, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("invalid name")
	}
	if !rc.ValidID(cfg.Username) || strings.TrimSpace(cfg.PasswordFile) == "" {
		return nil, fmt.Errorf("a valid username and passwordFile are required")
	}
	if cfg.ListenHost == "" {
		cfg.ListenHost = "127.0.0.1"
	}
	for _, host := range []string{cfg.ListenHost, cfg.AdvertisedHost} {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is4() || ip.IsMulticast() || host == "255.255.255.255" {
			return nil, fmt.Errorf("listenHost and advertisedHost must be IPv4 addresses")
		}
	}
	if cfg.AdvertisedHost == "0.0.0.0" {
		return nil, fmt.Errorf("advertisedHost must be reachable by the recorder")
	}
	if cfg.ONVIFPort == 0 {
		cfg.ONVIFPort = 8080
	}
	if cfg.RTSPPort == 0 {
		cfg.RTSPPort = 8554
	}
	if cfg.AdvertisedONVIFPort == 0 {
		cfg.AdvertisedONVIFPort = cfg.ONVIFPort
	}
	if cfg.AdvertisedRTSPPort == 0 {
		cfg.AdvertisedRTSPPort = cfg.RTSPPort
	}
	for _, port := range []int{cfg.ONVIFPort, cfg.RTSPPort, cfg.AdvertisedONVIFPort, cfg.AdvertisedRTSPPort} {
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("port %d outside 1..65535", port)
		}
	}
	if cfg.ONVIFPort == cfg.RTSPPort || cfg.AdvertisedONVIFPort == cfg.AdvertisedRTSPPort {
		return nil, fmt.Errorf("ONVIF and RTSP require distinct TCP ports")
	}
	var err error
	cfg.Video, err = cfg.Video.Normalize()
	if err != nil {
		return nil, err
	}
	// Deterministic UUIDv8 and locally administered unicast address. Keep
	// identity stable when changing passwords, display names and addresses.
	b := sha256.Sum256([]byte("rosettacam/device/v1/" + cfg.Identity))
	b[6] = b[6]&15 | 128
	b[8] = b[8]&63 | 128
	b[16] = b[16]&0xfc | 2
	cfg.Acceleration, err = cfg.Acceleration.Normalize()
	if err != nil {
		return nil, err
	}
	return &Device{camera: camera, cfg: cfg, ready: make(chan struct{}),
		uuid: fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:16]),
		mac:  net.HardwareAddr(b[16:22]).String()}, nil
}

func hostPort(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }

func (d *Device) DeviceURL() string { return d.baseURL() + "/onvif/device_service" }
func (d *Device) baseURL() string {
	return "http://" + hostPort(d.cfg.AdvertisedHost, d.cfg.AdvertisedONVIFPort)
}
func (d *Device) StreamURL() string {
	return "rtsp://" + hostPort(d.cfg.AdvertisedHost, d.cfg.AdvertisedRTSPPort) + "/" + d.camera
}

// Ready closes after the first complete keyframe can be described to clients.
func (d *Device) Ready() <-chan struct{} { return d.ready }

// Conflicts catches duplicate identities and TCP routes before any listeners open.
func (d *Device) Conflicts(other *Device) bool {
	a, b := d.cfg, other.cfg
	if a.Identity == b.Identity {
		return true
	}
	overlaps := func(x, y, m, n int) bool { return x == m || x == n || y == m || y == n }
	return (a.ListenHost == b.ListenHost || a.ListenHost == "0.0.0.0" || b.ListenHost == "0.0.0.0") && overlaps(a.ONVIFPort, a.RTSPPort, b.ONVIFPort, b.RTSPPort) ||
		a.AdvertisedHost == b.AdvertisedHost && overlaps(a.AdvertisedONVIFPort, a.AdvertisedRTSPPort, b.AdvertisedONVIFPort, b.AdvertisedRTSPPort)
}

func password(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("passwordFile: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 259))
	if err != nil {
		return "", fmt.Errorf("passwordFile: %w", err)
	}
	value := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if len(value) < 12 || len(value) > 256 || strings.IndexFunc(value, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return "", fmt.Errorf("passwordFile must contain a single password of 12 to 256 printable ASCII characters without spaces")
	}
	return value, nil
}
