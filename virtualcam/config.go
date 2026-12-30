// Package virtualcam exposes a passive recorder binding as one ONVIF device
// with one or more continuous H.264 streams. Use a separate binding for each camera.
package virtualcam

import (
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	rc "rosettacam"
	"rosettacam/internal/media"
)

// Video controls a profile. Zero FPS or a zero width/height pair requests
// one-time calibration from the source.
type Video = media.Config

// Stream selects an adapter input independently of the H.264 output settings.
// Multiple profiles can use the same camera input without an additional wake.
type Stream struct {
	SourceQuality string `yaml:"sourceQuality"`
	Video         `yaml:",inline"`
}

type profile struct {
	Stream
	measure             rc.MeasurementRequest
	token, name, suffix string
}

// Acceleration selects the media worker backend.
type Acceleration = media.Acceleration

// DynamicTiming controls all profiles of one camera. The zero value requires
// every reader of a profile to explicitly request dynamic timing.
type DynamicTiming string

const (
	TimingAuto   DynamicTiming = "auto"
	TimingAlways DynamicTiming = "always"
	TimingNever  DynamicTiming = "never"
)

func (t DynamicTiming) Validate() error {
	switch t {
	case "", TimingAuto, TimingAlways, TimingNever:
		return nil
	default:
		return fmt.Errorf("dynamicTiming must be auto, always or never")
	}
}

// Limiter caps concurrent live transcodes across a set of virtual cameras.
type Limiter = media.Limiter

func NewLimiter(n int) (*Limiter, error) { return media.NewLimiter(n) }

// Config contains no credentials other than a username and secret file path.
// The advertised address is independent of the bind address for Docker NAT.
type Config struct {
	// InputDefaults are provisional encoder settings, never explicit overrides.
	InputDefaults            map[string]Video  `yaml:"-"`
	Limiter                  *Limiter          `yaml:"-"`
	Acceleration             Acceleration      `yaml:"-"`
	DynamicTiming            DynamicTiming     `yaml:"-"`
	DisableActivityIndicator bool              `yaml:"-"`
	HideCameraName           bool              `yaml:"-"`
	Name                     string            `yaml:"name"`
	Identity                 string            `yaml:"identity"`
	ListenHost               string            `yaml:"listenHost"`
	AdvertisedHost           string            `yaml:"advertisedHost"`
	ONVIFPort                int               `yaml:"onvifPort"`
	RTSPPort                 int               `yaml:"rtspPort"`
	AdvertisedONVIFPort      int               `yaml:"advertisedOnvifPort"`
	AdvertisedRTSPPort       int               `yaml:"advertisedRtspPort"`
	DiscoveryInterface       string            `yaml:"discoveryInterface"`
	Username                 string            `yaml:"username"`
	PasswordFile             string            `yaml:"passwordFile"`
	Video                    Video             `yaml:"video"`
	Streams                  map[string]Stream `yaml:"streams"`
	MainStream               string            `yaml:"mainStream"`
}

// Device is a single-use RecorderAdapter. It never requests a wake.
type Device struct {
	camera    string
	cfg       Config
	uuid, mac string
	ready     chan struct{}
	profiles  []profile
	pipelines []*media.Pipeline // published by closing ready
}

func (cfg Config) profile(s Stream, token, name, suffix string) (profile, error) {
	if s.SourceQuality == "" {
		s.SourceQuality = rc.DefaultQuality
	}
	if !rc.ValidID(s.SourceQuality) {
		return profile{}, fmt.Errorf("sourceQuality must be a valid ID")
	}
	if (s.Width == 0) != (s.Height == 0) {
		return profile{}, fmt.Errorf("set width and height together or leave both automatic")
	}
	p := profile{Stream: s, token: token, name: name, suffix: suffix}
	if s.FPS == 0 {
		p.measure |= rc.MeasureFrameRate
	}
	initial := cfg.InputDefaults[s.SourceQuality]
	if s.Width == 0 {
		p.measure |= rc.MeasureResolution
		p.Width, p.Height = initial.Width, initial.Height
	}
	if p.BitrateKbps == 0 {
		p.BitrateKbps = initial.BitrateKbps
	}
	video, err := p.Video.Normalize()
	p.Video = video
	return p, err
}

func (cfg Config) profiles() ([]profile, error) {
	if cfg.Streams == nil {
		if cfg.MainStream != "" {
			return nil, fmt.Errorf("mainStream requires streams")
		}
		p, err := cfg.profile(Stream{Video: cfg.Video}, "main", cfg.Name, "")
		if err != nil {
			return nil, err
		}
		return []profile{p}, nil
	}
	if len(cfg.Streams) == 0 || cfg.Video != (Video{}) {
		return nil, fmt.Errorf("streams must be nonempty and cannot be combined with video")
	}
	ids := slices.Sorted(maps.Keys(cfg.Streams))
	if len(ids) == 1 && cfg.MainStream == "" {
		cfg.MainStream = ids[0]
	}
	if _, ok := cfg.Streams[cfg.MainStream]; !ok {
		return nil, fmt.Errorf("mainStream must name a configured stream")
	}
	// Keep the existing token and URI for the elected main profile. Other
	// profiles have stable tokens and paths regardless of YAML map order.
	out := make([]profile, 1, len(ids))
	for _, id := range ids {
		s := cfg.Streams[id]
		if !rc.ValidID(id) || id == "main" && id != cfg.MainStream {
			return nil, fmt.Errorf("invalid stream ID %q (main is reserved for the primary profile)", id)
		}
		token, suffix := id, "/"+id
		if id == cfg.MainStream {
			token, suffix = "main", ""
		}
		p, err := cfg.profile(s, token, cfg.Name+" ("+id+")", suffix)
		if err != nil {
			return nil, fmt.Errorf("streams.%s: %w", id, err)
		}
		if id == cfg.MainStream {
			out[0] = p
		} else {
			out = append(out, p)
		}
	}
	return out, nil
}

// StatusChangesOnly skips duplicate status JPEGs. Each output pipeline
// already clocks its own cached video and snapshots.
func (*Device) StatusChangesOnly() bool { return true }

func (d *Device) MeasureStream(camera, quality string) rc.MeasurementRequest {
	var want rc.MeasurementRequest
	if camera == d.camera {
		for _, p := range d.profiles {
			if p.SourceQuality == quality {
				want |= p.measure
			}
		}
	}
	return want
}

// Qualities lists the source inputs to request on this device's recorder
// binding, starting with the main profile's input.
func (d *Device) Qualities() []string {
	seen := make(map[string]bool)
	var out []string
	for _, p := range d.profiles {
		if !seen[p.SourceQuality] {
			out = append(out, p.SourceQuality)
			seen[p.SourceQuality] = true
		}
	}
	return out
}

func validIPv4(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is4() && !ip.IsMulticast() && host != "255.255.255.255"
}

var (
	hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	ipv4Part  = regexp.MustCompile(`^([0-9]+|0[xX][A-Fa-f0-9]*)$`)
)

// Validate names locally. A recorder may use a different DNS resolver.
// Never interpret a malformed or abbreviated IP literal as a hostname.
func validDNSHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	numeric := true
	for label := range strings.SplitSeq(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
		numeric = numeric && ipv4Part.MatchString(label)
	}
	return !numeric
}

func New(camera string, cfg Config) (*Device, error) {
	if err := cfg.DynamicTiming.Validate(); err != nil {
		return nil, err
	}
	if cfg.DynamicTiming == "" {
		cfg.DynamicTiming = TimingAuto
	}
	if err := media.ValidateClock(); err != nil {
		return nil, err
	}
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
	if !validIPv4(cfg.ListenHost) {
		return nil, fmt.Errorf("listenHost must be an IPv4 address")
	}
	if cfg.AdvertisedHost == "0.0.0.0" || !validIPv4(cfg.AdvertisedHost) && !validDNSHost(cfg.AdvertisedHost) {
		return nil, fmt.Errorf("advertisedHost must be an IPv4 address or DNS hostname reachable by the recorder")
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
	profiles, err := cfg.profiles()
	if err != nil {
		return nil, err
	}
	cfg.Video = profiles[0].Video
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
	return &Device{camera: camera, cfg: cfg, profiles: profiles, ready: make(chan struct{}),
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

// DynamicTiming returns the configured policy, independent of current readers.
func (d *Device) DynamicTiming() DynamicTiming { return d.cfg.DynamicTiming }

// ActivityIndicator reports whether all status views show alternating blocks.
func (d *Device) ActivityIndicator() bool { return !d.cfg.DisableActivityIndicator }

// StatusCameraName returns the label shared by all profiles of this device.
// The pixel font covers printable ASCII. Use the ID for other scripts and
// preserve the full display name in ONVIF metadata.
func (d *Device) StatusCameraName() string {
	if d.cfg.HideCameraName {
		return ""
	}
	name := strings.TrimSpace(d.cfg.Name)
	if strings.IndexFunc(name, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		return d.camera
	}
	return name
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
	sameHost := strings.EqualFold(strings.TrimSuffix(a.AdvertisedHost, "."), strings.TrimSuffix(b.AdvertisedHost, "."))
	return (a.ListenHost == b.ListenHost || a.ListenHost == "0.0.0.0" || b.ListenHost == "0.0.0.0") && overlaps(a.ONVIFPort, a.RTSPPort, b.ONVIFPort, b.RTSPPort) ||
		sameHost && overlaps(a.AdvertisedONVIFPort, a.AdvertisedRTSPPort, b.AdvertisedONVIFPort, b.AdvertisedRTSPPort)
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

// Build one complete target so each reader reconnects at most once.
func (p profile) calibrated(input *rc.StreamMeasurements) (Video, bool) {
	if input == nil || !input.Ready(p.measure) {
		return Video{}, false
	}
	v := p.Video
	if p.measure&rc.MeasureFrameRate != 0 {
		v.FPS = min(media.MaxFPS, input.FPS)
	}
	if p.measure&rc.MeasureResolution != 0 {
		v.Width, v.Height = media.FitSize(input.Width, input.Height)
	}
	return v, true
}
