// Package rosettacam connects battery camera sources to recorders. Camera and
// recorder adapters interact only through the proxy, never with each other.
package rosettacam

import (
	"context"
	"errors"
	"regexp"
	"time"
)

var (
	ErrInvalid     = errors.New("invalid configuration or request")
	ErrClosed      = errors.New("proxy or adapter closed")
	ErrDenied      = errors.New("access denied")
	ErrBusy        = errors.New("resource busy")
	ErrUnavailable = errors.New("source unavailable")
	ErrUnsupported = errors.New("capability unsupported")
	ErrExpired     = errors.New("session expired or unknown")
	ErrOverflow    = errors.New("consumer fell behind")
)

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// ValidID reports whether s is a valid camera, adapter, group or viewer ID.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// CameraAdapter represents one physical source. A vendor integration can share
// its own account connection among many adapters. All methods must be safe to
// call concurrently. Capabilities must be cached and must not wake a camera.
//
// Watch and Stream must return promptly on cancellation. Each callback is
// serial and must stop before return. Watch reports initial health (Offline
// with a fresh ID), current conditions, then changes without opening video.
// Never report the adapter's own pulls as Available or ExternalView.
// Stream returns nil when the source ends normally, ending motion and external
// view demand. Explicit recorder and manual leases have their own lifetimes.
// Return an error for an interrupted stream that can be retried. ErrDenied
// or ErrUnsupported stops automatic reconnects until the proxy is reopened.
type CameraAdapter interface {
	Capabilities() Capabilities
	Watch(ctx context.Context, emit func(Event)) error
	Stream(ctx context.Context, mode OpenMode, emit func(Frame)) error
}

// SnapshotCameraAdapter can provide one fresh, independently decodable
// picture for private artwork. The adapter chooses how to capture it.
// Honor cancellation promptly and never substitute a cached thumbnail.
// A native still ignores samples. A private video pull can use SnapshotFromStream.
// Finish all calls to samples.Observe before CaptureSnapshot returns.
type SnapshotCameraAdapter interface {
	CameraAdapter
	CaptureSnapshot(ctx context.Context, samples StreamSamples) (Frame, error)
}

// DefaultQuality selects the ordinary Stream input.
const DefaultQuality = "default"

// QualityCameraAdapter exposes camera inputs that can run together. Qualities
// returns cached IDs without contacting the device. The proxy always allows
// DefaultQuality, including alongside named inputs. StreamQualities replaces
// Stream for a pull with named inputs. It shares one wake and cancellation
// scope, emitting serial callbacks tagged with the requested input IDs.
type QualityCameraAdapter interface {
	CameraAdapter
	Qualities() []string
	StreamQualities(ctx context.Context, mode OpenMode, qualities []string, emit func(quality string, frame Frame)) error
}

type Capabilities struct {
	RemoteWake bool
}

type OpenMode uint8

const (
	// AttachOnly must never issue a wake command.
	AttachOnly OpenMode = iota
	AllowWake
)

type EventKind uint8

const (
	Motion    EventKind = iota + 1
	Available           // a stream is available for passive attachment
	Offline
	// ExternalView reports a verified viewer outside the proxy. An enabled
	// adapter may request a separate AllowWake pull by reporting true. It
	// must exclude its own viewers and report false when the last one leaves
	// or the signal is lost. This does not indicate motion.
	ExternalView
)

// Event represents a level change. Use a distinct ID per edge, reusing the
// same ID for duplicate deliveries. Zero At means receipt time.
type Event struct {
	ID     string
	Kind   EventKind
	Active bool
	At     time.Time
	// MotionTriggered applies only to Available(true). Set it when the
	// camera attributes this stream to motion. The separate Motion event
	// starts the hold. Other camera-initiated streams are independent.
	MotionTriggered bool
}

type Codec string

const (
	CodecH264 Codec = "h264"
	CodecH265 Codec = "h265"
)

// VideoPacket carries one complete Annex B access unit in decode order, up to
// 8 MiB. Every random access point must include its parameter sets in-band.
// PTS and DTS are source-relative, or zero when unavailable. The proxy derives
// Keyframe from the bitstream and assigns Sequence per camera and quality.
// A gap means a lost packet. Resume decoding only at a keyframe. Alarm edges
// can repeat the latest packet with the same Sequence.
type VideoPacket struct {
	Codec    Codec
	Data     []byte
	PTS, DTS time.Duration
	Keyframe bool
	Sequence uint64
}

// Frame holds a JPEG or compressed video with an optional JPEG preview.
// JPEGs are limited to 1 MiB, 4096 pixels per edge and 4096×2304 pixels total.
// For legacy recorders a "Live video" slate substitutes
// for an omitted preview. The producer must never mutate published byte slices.
// Each recorder receives its own copy.
type Frame struct {
	JPEG  []byte
	Video *VideoPacket
}

// RecorderAdapter represents a recorder integration. Run owns its scoped port
// until it returns and must respond to cancellation. A failure disconnects only
// this recorder. The proxy revokes its outstanding demand on disconnection.
type RecorderAdapter interface {
	Run(ctx context.Context, port RecorderPort) error
}

// StatusPreference lets a recorder with its own playback clock opt out of
// repeated ticks. Such recorders receive live JPEGs on arrival. By default
// JPEGs are sampled on the policy clock. Both modes receive initial status,
// state, motion, fault and format changes, and compressed packets immediately.
type StatusPreference interface {
	StatusChangesOnly() bool
}

// MeasurementRequest selects the metadata to learn once per source quality.
// Combine requests with |. Zero skips measurement.
type MeasurementRequest uint8

const (
	MeasureFrameRate MeasurementRequest = 1 << iota
	MeasureResolution
)

// MeasurementPreference lets recorders share a sampling window. The proxy
// combines the requests of all recorders subscribed to the same input.
type MeasurementPreference interface {
	MeasureStream(camera, quality string) MeasurementRequest
}

// StreamMeasurements contains the locked input values before scaling, rate
// limiting or other processing. Unrequested and unknown fields stay zero.
type StreamMeasurements struct {
	FPS           int
	Width, Height int
}

// Ready reports whether a recorder can apply every requested setting together.
func (m StreamMeasurements) Ready(want MeasurementRequest) bool {
	return (want&MeasureFrameRate == 0 || m.FPS > 0) &&
		(want&MeasureResolution == 0 || m.Width > 0 && m.Height > 0)
}

// BackgroundRenderer is an optional, private status-artwork input. The
// still must only be used to produce a blurred background. Never expose it
// as live video, a snapshot response or a recording. Calls may overlap Run
// and must honor cancellation. Discard captures older than a real session.
type BackgroundRenderer interface {
	RefreshBackground(ctx context.Context, camera string, capturedAt time.Time, still Frame) error
}

// RecorderPort grants passive access to mapped cameras. Request requires an
// additional explicit grant. Next has one consumer and is bounded. A recorder
// that misses too many state changes receives ErrOverflow and must disconnect.
type RecorderPort interface {
	Next(ctx context.Context) (Update, error)
	Snapshot(camera string) (Update, error)
	Request(Demand) error
}

type Action uint8

const (
	Start Action = iota + 1
	Renew
	End
)

// Demand addresses one session within a recorder and camera. Start and Renew
// require a positive TTL. End is idempotent and needs no TTL. Use a new
// session ID for each view. Adapters must discard stale signals before sending.
type Demand struct {
	Camera  string
	Session string
	Action  Action
	TTL     time.Duration
}

type State string

const (
	Sleeping    State = "sleeping"
	Waking      State = "waking"
	Live        State = "live"
	Unavailable State = "unavailable"
)

// Update combines a frame and the current alarm state. Quality identifies
// the upstream input, including on slates. Sequence increases per virtual
// camera across qualities and transitions. Fault is a sanitized category.
type Update struct {
	Camera   string
	Quality  string
	Measured StreamMeasurements
	State    State
	Motion   bool
	Frame    Frame
	Sequence uint64
	At       time.Time
	Fault    string
}
