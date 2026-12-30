// Package onvif implements a read-only subset of ONVIF device, media and
// PullPoint services for one virtual camera.
package onvif

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	soapNS           = "http://www.w3.org/2003/05/soap-envelope"
	deviceNS         = "http://www.onvif.org/ver10/device/wsdl"
	mediaNS          = "http://www.onvif.org/ver10/media/wsdl"
	media2NS         = "http://www.onvif.org/ver20/media/wsdl"
	eventsNS         = "http://www.onvif.org/ver10/events/wsdl"
	notifyNS         = "http://docs.oasis-open.org/wsn/b-2"
	subscriptionPath = "/onvif/pull/"
	maxRequest       = 64 << 10
)

// Profile describes one H.264 output and its passive JPEG snapshot.
type Profile struct {
	Token, Name, StreamURL          string
	Width, Height, FPS, BitrateKbps int
	Snapshot                        func() []byte
}

// Config contains stable camera identity and externally visible URLs.
// Profiles are in discovery order with the main profile first. An empty
// slice uses the legacy single-stream settings directly on Config.
type Config struct {
	ID, Name, UUID, MAC, Host, BaseURL, StreamURL, Username, Password string
	Width, Height, FPS, BitrateKbps                                   int
	Snapshot                                                          func() []byte
	Profiles                                                          []Profile
}

type Handler struct {
	cfg        Config
	profilesMu sync.RWMutex // protects the output dimensions and rate of each profile
	auth       authState
	events     eventState
}

// SetVideoFormat publishes the encoder's calibrated dimensions and rate in
// one step so Media and Media2 never report a mixture of old and new values.
func (h *Handler) SetVideoFormat(token string, width, height, fps int) {
	if token == "" || width <= 0 || height <= 0 || fps <= 0 {
		return
	}
	h.profilesMu.Lock()
	defer h.profilesMu.Unlock()
	for i := range h.cfg.Profiles {
		p := &h.cfg.Profiles[i]
		if p.Token == token {
			p.Width, p.Height, p.FPS = width, height, fps
			return
		}
	}
}

func New(cfg Config) *Handler {
	if len(cfg.Profiles) == 0 {
		cfg.Profiles = []Profile{{
			Token: "main", Name: cfg.Name, StreamURL: cfg.StreamURL, Snapshot: cfg.Snapshot,
			Width: cfg.Width, Height: cfg.Height, FPS: cfg.FPS, BitrateKbps: cfg.BitrateKbps,
		}}
	} else {
		cfg.Profiles = slices.Clone(cfg.Profiles)
	}
	return &Handler{cfg: cfg, auth: authState{challenges: make(map[string]*challenge), tokens: make(map[string]time.Time)}, events: eventState{subs: make(map[string]*subscription)}}
}

// Fields are matched by XML local name inside the single operation. Prefixes
// are assigned by the client and may differ from the response prefixes.
type operation struct {
	XMLName                                          xml.Name
	IncludeCapability                                bool
	Category                                         []string
	Type                                             []string
	ProfileToken, ConfigurationToken, Token          string
	InitialTerminationTime, TerminationTime, Timeout string
	MessageLimit                                     int
}
type envelope struct {
	XMLName   xml.Name      `xml:"Envelope"`
	MessageID string        `xml:"Header>MessageID"`
	Security  usernameToken `xml:"Header>Security>UsernameToken"`
	Body      struct {
		Calls []operation `xml:",any"`
	}
}

func parseEnvelope(data []byte) (envelope, error) {
	var e envelope
	// Bound nesting before unmarshalling. No DTDs, concatenated envelopes or
	// operation smuggling across multiple Body elements.
	dec := xml.NewDecoder(bytes.NewReader(data))
	depth, roots, bodies := 0, 0, 0
	for {
		token, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return e, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
			if depth == 1 {
				roots++
			}
			if depth == 2 && t.Name.Local == "Body" {
				bodies++
			}
			if depth > 32 {
				return e, fmt.Errorf("deep XML")
			}
		case xml.EndElement:
			depth--
		case xml.Directive:
			return e, fmt.Errorf("XML directives are disabled")
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return e, fmt.Errorf("text outside document")
			}
		}
	}
	if roots != 1 || bodies != 1 {
		return e, fmt.Errorf("expected one envelope and body")
	}
	if err := xml.Unmarshal(data, &e); err != nil {
		return e, err
	}
	if e.XMLName.Space != soapNS || len(e.Body.Calls) != 1 {
		return e, fmt.Errorf("expected one SOAP 1.2 operation")
	}
	return e, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.cfg.Username == "" || h.cfg.Password == "" {
		http.Error(w, "camera credentials unavailable", http.StatusServiceUnavailable)
		return
	}
	var namespace string
	switch r.URL.Path {
	case "/snapshot.jpg":
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !h.digest(r) {
			h.unauthorized(w)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		tokens, specified := query["profile"]
		if err != nil || specified && (len(tokens) != 1 || tokens[0] == "") {
			http.Error(w, "invalid profile", http.StatusBadRequest)
			return
		}
		h.profilesMu.RLock()
		profile, ok := h.profile(query.Get("profile"))
		h.profilesMu.RUnlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if profile.Snapshot == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		b := profile.Snapshot()
		if len(b) == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		if r.Method == "GET" {
			w.Write(b)
		}
		return
	case "/onvif/device_service":
		namespace = deviceNS
	case "/onvif/media_service":
		namespace = mediaNS
	case "/onvif/media2_service":
		namespace = media2NS
	case "/onvif/events_service":
		namespace = eventsNS
	default:
		if !strings.HasPrefix(r.URL.Path, subscriptionPath) {
			http.NotFound(w, r)
			return
		}
		namespace = eventsNS
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	// Some HTTP Digest clients first send an empty POST to obtain a nonce
	// and transmit their SOAP body only on the authenticated retry.
	if len(data) == 0 && r.Header.Get("Authorization") == "" {
		h.unauthorized(w)
		return
	}
	env, err := parseEnvelope(data)
	if err != nil {
		http.Error(w, "invalid SOAP request", http.StatusBadRequest)
		return
	}
	op := env.Body.Calls[0]
	if op.XMLName.Space != "" {
		namespace = op.XMLName.Space
	}
	name := op.XMLName.Local
	// GetSystemDateAndTime is necessary to construct a fresh UsernameToken.
	public := namespace == deviceNS && name == "GetSystemDateAndTime"
	if !public && !h.digest(r) && !h.token(env.Security) {
		h.unauthorized(w)
		return
	}

	var result string
	var fault string
	switch namespace {
	case deviceNS:
		result = h.device(op)
	case mediaNS, media2NS:
		result, fault = h.media(op, namespace == media2NS)
	case eventsNS, notifyNS:
		result, fault = h.eventRequest(r.Context(), r.URL.Path, op)
	}
	if result == "" && fault == "" {
		fault = "ActionNotSupported"
	}
	action := responseAction(namespace, name)
	status := http.StatusOK
	if fault != "" {
		status = http.StatusInternalServerError
		action = "http://www.w3.org/2005/08/addressing/fault"
		result = fmt.Sprintf(`<s:Fault><s:Code><s:Value>s:Sender</s:Value><s:Subcode><s:Value>ter:%s</s:Value></s:Subcode></s:Code><s:Reason><s:Text xml:lang="en">%s</s:Text></s:Reason></s:Fault>`, fault, fault)
	}
	w.Header().Set("Content-Type", `application/soap+xml; charset=utf-8; action="`+action+`"`)
	w.WriteHeader(status)
	relation := ""
	if env.MessageID != "" {
		relation = "<wsa:RelatesTo>" + escape(env.MessageID) + "</wsa:RelatesTo>"
	}
	fmt.Fprintf(w, envelopeStart+`<s:Header><wsa:Action>%s</wsa:Action><wsa:MessageID>urn:uuid:%s</wsa:MessageID>%s<wsa:To>http://www.w3.org/2005/08/addressing/anonymous</wsa:To></s:Header><s:Body>%s</s:Body></s:Envelope>`, action, uuid(), relation, result)
}

func uuid() string {
	s := randomID()
	return s[:8] + "-" + s[8:12] + "-4" + s[13:16] + "-8" + s[17:20] + "-" + s[20:]
}
func escape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}
func responseAction(namespace, name string) string {
	switch name {
	case "PullMessages", "SetSynchronizationPoint":
		return eventsNS + "/PullPointSubscription/" + name + "Response"
	case "Renew", "Unsubscribe":
		return "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/" + name + "Response"
	}
	if namespace == eventsNS {
		namespace += "/EventPortType"
	}
	return namespace + "/" + name + "Response"
}

const envelopeStart = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="` + soapNS + `" xmlns:tds="` + deviceNS + `"
 xmlns:trt="` + mediaNS + `" xmlns:tr2="` + media2NS + `"
 xmlns:tev="` + eventsNS + `" xmlns:wsnt="` + notifyNS + `"
 xmlns:wsa="http://www.w3.org/2005/08/addressing"
 xmlns:wstop="http://docs.oasis-open.org/wsn/t-1"
 xmlns:tns1="http://www.onvif.org/ver10/topics"
 xmlns:ter="http://www.onvif.org/ver10/error"
 xmlns:tt="http://www.onvif.org/ver10/schema"
 xmlns:xsd="http://www.w3.org/2001/XMLSchema">`
