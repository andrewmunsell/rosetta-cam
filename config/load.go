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
	Codec          rc.Codec      `yaml:"codec"`
	Account        string        `yaml:"account"`
	Device         string        `yaml:"device"`
	LiveVideo      *bool         `yaml:"liveVideo"`
	FollowLiveView *bool         `yaml:"followLiveView"`
	Type           string        `yaml:"type"`
	Group          string        `yaml:"group"`
	SelfWakeOnly   bool          `yaml:"selfWakeOnly"`
	Latency        time.Duration `yaml:"latency"`
	Interval       time.Duration `yaml:"interval"`
}

type recorder struct {
	Type        string             `yaml:"type"`
	Cameras     []string           `yaml:"cameras"`
	AllowDemand bool               `yaml:"allowDemand"`
	History     int                `yaml:"history"`
	Directory   string             `yaml:"directory"`
	ONVIF       *virtualcam.Config `yaml:"onvif"`
}

// Load checks one YAML document, including all references and policy values.
// It starts no workers and creates no files. Capture and password paths are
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
	if err := yaml.Load(data, &doc, yaml.WithKnownFields(), yaml.WithUniqueKeys()); err != nil {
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
	accounts, err := d.eufyAccounts(base)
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
