package media

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	rc "rosettacam"
)

type Acceleration struct {
	Backend  string `yaml:"backend"`
	Device   string `yaml:"device"`
	Fallback string `yaml:"fallback"`
}

var renderNode = regexp.MustCompile(`^/dev/dri/renderD[0-9]{1,4}$`)

func (a Acceleration) Normalize() (Acceleration, error) {
	if a.Backend == "" {
		a.Backend = "software"
	}
	if a.Backend != "intel" && a.Backend != "software" && a.Backend != "auto" {
		return a, errors.New("acceleration.backend must be software, intel or auto")
	}
	if a.Device == "" {
		a.Device = "/dev/dri/renderD128"
	}
	if !renderNode.MatchString(a.Device) {
		return a, errors.New("acceleration.device must be a /dev/dri/renderD<number> path")
	}
	if a.Fallback == "" {
		a.Fallback = "disabled"
		if a.Backend == "auto" {
			a.Fallback = "software"
		}
	}
	if a.Fallback != "disabled" && a.Fallback != "software" {
		return a, errors.New("acceleration.fallback must be disabled or software")
	}
	return a, nil
}

func (a Acceleration) preferred() string {
	if a.Backend != "auto" {
		return a.Backend
	}
	if _, err := os.Stat(a.Device); err != nil && a.Fallback == "software" {
		return "software"
	}
	return "intel"
}

const (
	feedJPEG byte = iota + 1
	feedAVC
	feedHEVC
	tick
	snapshot
	feedPNG
	background
	idrTick
	configure
	still
)

// A child owns all decoded surfaces. Only encoded bytes cross its pipes.
// Calls are sequential, including explicit snapshot requests.
type native struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	in     io.WriteCloser
	out    io.ReadCloser
	log    errorLog
	first  bool
	cfg    Config
}

func startNative(ctx context.Context, c Config, backend, device string) (*native, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "rosetta-media", strconv.Itoa(c.Width), strconv.Itoa(c.Height), strconv.Itoa(c.FPS), strconv.Itoa(c.BitrateKbps), backend, device)
	n := &native{cmd: cmd, cancel: cancel, first: true, cfg: c}
	cmd.Env = []string{"LC_ALL=C"}
	cmd.Stderr = &n.log
	var err error
	n.in, err = cmd.StdinPipe()
	if err == nil {
		n.out, err = cmd.StdoutPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		if n.in != nil {
			n.in.Close()
		}
		if n.out != nil {
			n.out.Close()
		}
		return nil, fmt.Errorf("start rosetta-media: %w", err)
	}
	return n, nil
}

func (n *native) close() string {
	n.in.Close()
	kill := time.AfterFunc(time.Second, n.cancel)
	n.cmd.Wait()
	kill.Stop()
	n.cancel()
	return strings.TrimSpace(n.log.text.String())
}

func (n *native) exchange(op byte, b []byte) ([]byte, error) {
	if len(b) > rc.MaxVideoPacketSize {
		return nil, rc.ErrInvalid
	}
	watchdog := time.AfterFunc(5*time.Second, n.cancel)
	defer watchdog.Stop()
	var header [5]byte
	header[0] = op
	binary.BigEndian.PutUint32(header[1:], uint32(len(b)))
	if _, err := n.in.Write(header[:]); err != nil {
		return nil, err
	}
	if len(b) > 0 {
		if _, err := n.in.Write(b); err != nil {
			return nil, err
		}
	}
	if _, err := io.ReadFull(n.out, header[:4]); err != nil {
		return nil, err
	}
	size := binary.BigEndian.Uint32(header[:4])
	if size > rc.MaxVideoPacketSize || (op < tick || op == feedPNG || op == configure) && size != 0 || (op == snapshot || op == background || op == still) && size > 1<<20 {
		return nil, rc.ErrInvalid
	}
	if size == 0 {
		return nil, nil
	}
	payload := make([]byte, size)
	_, err := io.ReadFull(n.out, payload)
	return payload, err
}

func (n *native) feed(f rc.Frame) error {
	op, b := feedJPEG, f.JPEG
	if v := f.Video; v != nil {
		switch v.Codec {
		case rc.CodecH264:
			op = feedAVC
		case rc.CodecH265:
			op = feedHEVC
		default:
			return rc.ErrUnsupported
		}
		b = v.Data
	}
	_, err := n.exchange(op, b)
	return err
}

func (n *native) encode() (h264.AnnexB, error) {
	return n.encodeTick(false)
}

func (n *native) configure(c Config) error {
	if n.cfg == c {
		return nil
	}
	if normalized, err := c.Normalize(); err != nil || normalized != c || c.BitrateKbps != n.cfg.BitrateKbps {
		return rc.ErrInvalid
	}
	var data [5]byte
	data[0] = byte(c.FPS)
	binary.BigEndian.PutUint16(data[1:3], uint16(c.Width))
	binary.BigEndian.PutUint16(data[3:5], uint16(c.Height))
	if _, err := n.exchange(configure, data[:]); err != nil {
		return err
	}
	n.first, n.cfg = true, c
	return nil
}

func (n *native) encodeTick(refresh bool) (h264.AnnexB, error) {
	op := tick
	if refresh {
		op = idrTick
	}
	data, err := n.exchange(op, nil)
	if err != nil || len(data) == 0 {
		return nil, err
	}
	var au h264.AnnexB
	if err := au.Unmarshal(data); err != nil {
		return nil, err
	}
	var idr, sps, pps, picture bool
	for _, nal := range au {
		switch nal[0] & 31 {
		case 7:
			sps = true
		case 8:
			pps = true
		case 5:
			idr = true
		case 1:
			picture = true
		}
	}
	if !idr && (n.first || refresh || !picture) || idr && (!sps || !pps) {
		return nil, errors.New("missing H.264 picture or parameter sets")
	}
	n.first = false
	return au, nil
}
