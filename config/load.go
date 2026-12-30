// Package config translates Rosetta Cam YAML into the core's in-process
// adapters. Importing the core alone does not pull in a YAML parser.
package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	rc "rosettacam"
	"rosettacam/adapters/camera/eufy"
	"rosettacam/testkit/capture"
	"rosettacam/testkit/encoded"
	"rosettacam/testkit/sim"
	"rosettacam/virtualcam"
)

const Version = "rosettacam/v1"

// Plan holds validated adapter bindings and an optional event schedule.
// Load a fresh plan for each run.
type Plan struct {
	Eufy       map[string]eufy.Account
	Config     rc.Config
	Simulation Simulation
}

type document struct {
	Media struct {
		Acceleration virtualcam.Acceleration `yaml:"acceleration"`
		Limits       struct {
			MaxConcurrentTranscodes int `yaml:"maxConcurrentTranscodes"`
		} `yaml:"limits"`
	} `yaml:"media"`
	Adapters   adapters            `yaml:"adapters"`
	APIVersion string              `yaml:"apiVersion"`
	Policy     rc.Policy           `yaml:"policy"`
	Cameras    map[string]camera   `yaml:"cameras"`
	Recorders  map[string]recorder `yaml:"recorders"`
	Simulation Simulation          `yaml:"simulation"`
}

type camera struct {
	ActivityIndicator *bool                    `yaml:"activityIndicator"`
	DynamicTiming     virtualcam.DynamicTiming `yaml:"dynamicTiming"`
	Codec             rc.Codec                 `yaml:"codec"`
	Account           string                   `yaml:"account"`
	Device            string                   `yaml:"device"`
	DeviceID          *string                  `yaml:"deviceId"`
	LiveVideo         *bool                    `yaml:"liveVideo"`
	FollowLiveView    *bool                    `yaml:"followLiveView"`
	Type              string                   `yaml:"type"`
	Group             string                   `yaml:"group"`
	SelfWakeOnly      bool                     `yaml:"selfWakeOnly"`
	Latency           time.Duration            `yaml:"latency"`
	Interval          time.Duration            `yaml:"interval"`
}

type recorder struct {
	Type        string             `yaml:"type"`
	Cameras     []string           `yaml:"cameras"`
	AllowDemand bool               `yaml:"allowDemand"`
	History     int                `yaml:"history"`
	Directory   string             `yaml:"directory"`
	ONVIF       *virtualcam.Config `yaml:"onvif"`
}

// Encoded simulators offer three independent inputs. Different center
// patches make a routing error visible even after downscaling.
var simQualities = map[string]struct {
	video  virtualcam.Video
	marker uint8
}{
	"high":   {virtualcam.Video{Width: 1280, Height: 720, FPS: 10, BitrateKbps: 1500}, 220},
	"medium": {virtualcam.Video{Width: 640, Height: 360, FPS: 10, BitrateKbps: 650}, 152},
	"low":    {virtualcam.Video{Width: 320, Height: 180, FPS: 10, BitrateKbps: 250}, 80},
}

// Load checks one YAML document, including all references and policy values.
// It starts no workers and creates no files. Capture and account file paths are
// resolved against the configuration file's directory.
func Load(path string) (*Plan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const maxSize = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSize {
		return nil, fmt.Errorf("%s: %w: exceeds 1 MiB", path, rc.ErrInvalid)
	}

	var doc document
	if err := decodeDocument(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w: %v", path, rc.ErrInvalid, err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	plan, err := doc.build(filepath.Dir(abs))
	if err != nil {
		if !errors.Is(err, rc.ErrInvalid) {
			err = fmt.Errorf("%w: %v", rc.ErrInvalid, err)
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return plan, nil
}

// The Go API uses zero for automatic frame rate. Normalize the YAML spelling
// on the original mapping tree, keeping duplicate keys and source locations
// intact for the strict decoder. Never expand aliases while walking the tree.
func decodeDocument(data []byte, doc *document) error {
	var tree yaml.Node
	if err := yaml.Load(data, &tree); err != nil {
		return err
	}
	for _, root := range tree.Content {
		if err := normalizeFPS(root, "recorders", "*", "onvif", "video"); err != nil {
			return err
		}
		if err := normalizeFPS(root, "recorders", "*", "onvif", "streams", "*"); err != nil {
			return err
		}
	}
	return tree.Load(doc, yaml.WithKnownFields(), yaml.WithUniqueKeys())
}

func normalizeFPS(n *yaml.Node, path ...string) error {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 1; i < len(n.Content); i += 2 {
		key, value := n.Content[i-1].Value, n.Content[i]
		if len(path) > 0 {
			if path[0] == "*" || path[0] == key {
				if err := normalizeFPS(value, path[1:]...); err != nil {
					return err
				}
			}
			continue
		}
		if key != "fps" {
			continue
		}
		if value.Kind == yaml.AliasNode {
			value = value.Alias
		}
		if value.Kind == yaml.ScalarNode && value.ShortTag() == "!!str" && value.Value == "auto" {
			// Replace only this reference, leaving any anchored value intact.
			v := *value
			v.Tag, v.Style, v.Value = "!!int", 0, "0"
			n.Content[i] = &v
			continue
		}
		var fps int
		if value.Kind != yaml.ScalarNode || value.ShortTag() != "!!int" || value.Decode(&fps) != nil || fps <= 0 {
			return fmt.Errorf("line %d: fps must be auto or a positive integer", value.Line)
		}
	}
	return nil
}

func (d document) build(base string) (*Plan, error) {
	if d.APIVersion != Version {
		return nil, fmt.Errorf("apiVersion must be %q", Version)
	}
	cfg := rc.Config{Policy: d.Policy, Cameras: make(map[string]rc.Camera), Recorders: make(map[string]rc.Recorder)}
	acceleration, err := d.Media.Acceleration.Normalize()
	if err != nil {
		return nil, err
	}
	limit, err := virtualcam.NewLimiter(d.Media.Limits.MaxConcurrentTranscodes)
	if err != nil {
		return nil, err
	}
	paths := &accountPaths{base: base}
	accounts, err := d.eufyAccounts(paths)
	if err != nil {
		return nil, err
	}
	bound := make(map[string]map[string]rc.CameraAdapter)
	for name, a := range accounts {
		if len(a.Devices) > 0 {
			bound[name] = a.Bind()
		}
	}
	for id, c := range d.Cameras {
		if err := c.DynamicTiming.Validate(); err != nil {
			return nil, fmt.Errorf("cameras.%s: %w", id, err)
		}
		if c.Type == "eufy" {
			cfg.Cameras[id] = rc.Camera{Group: c.Group, Adapter: bound[c.Account][c.Device]}
			continue
		}
		if c.Type != "sim" {
			return nil, fmt.Errorf("cameras.%s.type: expected sim or eufy, got %q", id, c.Type)
		}
		if c.Latency < 0 || c.Interval < 0 {
			return nil, fmt.Errorf("cameras.%s: latency and interval must be nonnegative", id)
		}
		opts := sim.CameraConfig{SelfWakeOnly: c.SelfWakeOnly, Latency: c.Latency, Interval: c.Interval}
		switch c.Codec {
		case "", "jpeg":
		case rc.CodecH264, rc.CodecH265:
			opts.QualityClips = make(map[string]func(context.Context) ([]rc.VideoPacket, error))
			for name, tier := range simQualities {
				opts.QualityClips[name] = func(ctx context.Context) ([]rc.VideoPacket, error) {
					v := tier.video
					return encoded.Generate(ctx, c.Codec, v.Width, v.Height, v.FPS, tier.marker)
				}
			}
			opts.Clip = func(ctx context.Context) ([]rc.VideoPacket, error) {
				marker := uint8(224)
				if c.Codec == rc.CodecH265 {
					marker = 136
				}
				return encoded.Generate(ctx, c.Codec, 1280, 720, 10, marker)
			}
		default:
			return nil, fmt.Errorf("cameras.%s.codec: expected jpeg, h264 or h265", id)
		}
		cfg.Cameras[id] = rc.Camera{Group: c.Group, Adapter: sim.NewCamera(id, opts)}
	}
	dirs := make(map[string]string)
	devices := make(map[string]*virtualcam.Device)
	for id, r := range d.Recorders {
		binding := rc.Recorder{Cameras: r.Cameras, AllowDemand: r.AllowDemand}
		if r.Type != "onvif" && r.ONVIF != nil {
			return nil, fmt.Errorf("recorders.%s: onvif settings require type onvif", id)
		}
		switch r.Type {
		case "onvif":
			if r.ONVIF == nil || len(r.Cameras) != 1 {
				return nil, fmt.Errorf("recorders.%s: onvif requires one camera and an onvif section", id)
			}
			if r.AllowDemand || r.History != 0 || r.Directory != "" {
				return nil, fmt.Errorf("recorders.%s: onvif cannot use allowDemand, history or directory", id)
			}
			opts := *r.ONVIF
			opts.Acceleration, opts.Limiter = acceleration, limit
			c := d.Cameras[r.Cameras[0]]
			opts.DynamicTiming = c.DynamicTiming
			opts.DisableActivityIndicator = c.ActivityIndicator != nil && !*c.ActivityIndicator
			if c.Type == "sim" {
				for id, stream := range opts.Streams {
					if tier, ok := simQualities[stream.SourceQuality]; ok {
						if stream.Width == 0 && stream.Height == 0 {
							stream.Width, stream.Height = tier.video.Width, tier.video.Height
						}
						if stream.BitrateKbps == 0 {
							stream.BitrateKbps = tier.video.BitrateKbps
						}
						opts.Streams[id] = stream
					}
				}
			}
			if strings.TrimSpace(opts.PasswordFile) != "" && !filepath.IsAbs(opts.PasswordFile) {
				opts.PasswordFile = filepath.Join(base, opts.PasswordFile)
			}
			device, err := virtualcam.New(r.Cameras[0], opts)
			if err != nil {
				return nil, fmt.Errorf("recorders.%s.onvif: %w", id, err)
			}
			for prev, other := range devices {
				if device.Conflicts(other) {
					return nil, fmt.Errorf("recorders.%s.onvif: duplicate identity or overlapping TCP endpoints with %q", id, prev)
				}
			}
			devices[id] = device
			binding.Adapter = device
			binding.Qualities = device.Qualities()
		case "sim":
			if r.Directory != "" {
				return nil, fmt.Errorf("recorders.%s: directory is only valid for capture", id)
			}
			if r.History < 0 {
				return nil, fmt.Errorf("recorders.%s.history must be nonnegative", id)
			}
			binding.Adapter = sim.NewRecorder(r.History)
		case "capture":
			if r.AllowDemand || r.History != 0 {
				return nil, fmt.Errorf("recorders.%s: capture cannot request video or retain in-memory history", id)
			}
			if strings.TrimSpace(r.Directory) == "" {
				return nil, fmt.Errorf("recorders.%s.directory is required", id)
			}
			if d.Simulation.Duration <= 0 {
				return nil, fmt.Errorf("recorders.%s: capture requires a positive simulation.duration", id)
			}
			dir := filepath.Clean(r.Directory)
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(base, dir)
			}
			if prev, ok := dirs[dir]; ok {
				return nil, fmt.Errorf("recorders.%s.directory is also used by %q", id, prev)
			}
			dirs[dir] = id
			binding.Adapter = CaptureDir(dir)
		default:
			return nil, fmt.Errorf("recorders.%s.type: expected sim, capture or onvif, got %q", id, r.Type)
		}
		cfg.Recorders[id] = binding
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := d.Simulation.validate(cfg); err != nil {
		return nil, err
	}
	return &Plan{Config: cfg, Simulation: d.Simulation, Eufy: accounts}, nil
}

// CaptureDir is a passive recorder that delays opening its absolute output
// directory until the proxy starts, so validation never writes to disk.
type CaptureDir string

func (dir CaptureDir) Run(ctx context.Context, port rc.RecorderPort) error {
	rec, err := capture.New(string(dir))
	if err != nil {
		return err
	}
	return rec.Run(ctx, port)
}
