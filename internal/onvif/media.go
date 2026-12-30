package onvif

import (
	"crypto/sha256"
	"fmt"
	"log"
	"net/url"
	"os"
	"slices"
	"strings"
)

func (h *Handler) mediaCapabilities(v2 bool) string {
	if v2 {
		return fmt.Sprintf(`<tr2:Capabilities SnapshotUri="true"><tr2:ProfileCapabilities MaximumNumberOfProfiles="%d" ConfigurationsSupported="VideoSource VideoEncoder"/><tr2:StreamingCapabilities RTSPStreaming="true" RTPMulticast="false" RTP_RTSP_TCP="true"/></tr2:Capabilities>`, len(h.cfg.Profiles))
	}
	return fmt.Sprintf(`<trt:Capabilities SnapshotUri="true"><trt:ProfileCapabilities MaximumNumberOfProfiles="%d"/><trt:StreamingCapabilities RTPMulticast="false" RTP_TCP="false" RTP_RTSP_TCP="true"/></trt:Capabilities>`, len(h.cfg.Profiles))
}

// Caller holds profilesMu for the copy, never for snapshot acquisition.
func (h *Handler) profile(token string) (Profile, bool) {
	if token == "" {
		return h.cfg.Profiles[0], true
	}
	for _, p := range h.cfg.Profiles {
		if p.Token == token {
			return p, true
		}
	}
	return Profile{}, false
}

// Keep the original encoder token for the default profile. The token for
// each additional encoder is stable across profile reordering.
func (p Profile) encoderToken() string {
	if p.Token == "main" {
		return "encoder"
	}
	if len("encoder-")+len(p.Token) > 64 {
		// ReferenceToken is limited to 64 characters.
		return fmt.Sprintf("%x", sha256.Sum256([]byte(p.Token)))
	}
	return "encoder-" + p.Token
}

func resolution(width, height int) string {
	return fmt.Sprintf(`<tt:Width>%d</tt:Width><tt:Height>%d</tt:Height>`, width, height)
}

// All profiles show the same full field of view. Expose one shared source
// whose bounds cover every encoder, even when the default is a substream.
type videoSource struct{ width, height, fps, uses int }

func (h *Handler) videoSource() videoSource {
	s := videoSource{uses: len(h.cfg.Profiles)}
	for _, p := range h.cfg.Profiles {
		s.width, s.height, s.fps = max(s.width, p.Width), max(s.height, p.Height), max(s.fps, p.FPS)
	}
	return s
}

func (s videoSource) config(tag string) string {
	return fmt.Sprintf(`<%s token="source"><tt:Name>Source</tt:Name><tt:UseCount>%d</tt:UseCount><tt:SourceToken>source</tt:SourceToken><tt:Bounds x="0" y="0" width="%d" height="%d"/></%s>`, tag, s.uses, s.width, s.height, tag)
}

func (s videoSource) options(prefix string) string {
	fixed := func(name string, value int) string {
		return fmt.Sprintf(`<tt:%sRange><tt:Min>%d</tt:Min><tt:Max>%d</tt:Max></tt:%sRange>`, name, value, value, name)
	}
	bounds := fixed("X", 0) + fixed("Y", 0) + fixed("Width", s.width) + fixed("Height", s.height)
	return fmt.Sprintf(`<%s:Options MaximumNumberOfProfiles="%d"><tt:BoundsRange>%s</tt:BoundsRange><tt:VideoSourceTokensAvailable>source</tt:VideoSourceTokensAvailable></%s:Options>`, prefix, s.uses, bounds, prefix)
}

func (p Profile) encoder(tag string, v2 bool) string {
	attrs := ""
	body := `<tt:Name>H264</tt:Name><tt:UseCount>1</tt:UseCount><tt:Encoding>H264</tt:Encoding><tt:Resolution>` + resolution(p.Width, p.Height) + `</tt:Resolution>`
	if v2 {
		attrs = fmt.Sprintf(` GovLength="%d" Profile="Baseline"`, p.FPS)
		body += fmt.Sprintf(`<tt:RateControl ConstantBitRate="false"><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl><tt:Quality>5</tt:Quality>`, p.FPS, p.BitrateKbps)
	} else {
		body += fmt.Sprintf(`<tt:Quality>5</tt:Quality><tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl><tt:H264><tt:GovLength>%d</tt:GovLength><tt:H264Profile>Baseline</tt:H264Profile></tt:H264>
<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address><tt:Port>0</tt:Port><tt:TTL>1</tt:TTL><tt:AutoStart>false</tt:AutoStart></tt:Multicast><tt:SessionTimeout>PT60S</tt:SessionTimeout>`, p.FPS, p.BitrateKbps, p.FPS)
	}
	return fmt.Sprintf(`<%s token="%s"%s>%s</%s>`, tag, escape(p.encoderToken()), attrs, body, tag)
}

func (p Profile) profileXML(tag string, source videoSource, v2 bool, types []string) string {
	var content string
	if v2 {
		all := len(types) == 0 || slices.Contains(types, "All")
		content = "<tr2:Name>" + escape(p.Name) + "</tr2:Name><tr2:Configurations>"
		if all || slices.Contains(types, "VideoSource") {
			content += source.config("tr2:VideoSource")
		}
		if all || slices.Contains(types, "VideoEncoder") {
			content += p.encoder("tr2:VideoEncoder", true)
		}
		content += "</tr2:Configurations>"
	} else {
		content = "<tt:Name>" + escape(p.Name) + "</tt:Name>" + source.config("tt:VideoSourceConfiguration") + p.encoder("tt:VideoEncoderConfiguration", false)
	}
	return fmt.Sprintf(`<%s token="%s" fixed="true">%s</%s>`, tag, escape(p.Token), content, tag)
}

func encoderOptions(profiles []Profile, v2 bool) string {
	var b strings.Builder
	lo, hi := profiles[0].FPS, profiles[0].FPS
	for _, p := range profiles {
		res := resolution(p.Width, p.Height)
		if v2 {
			fmt.Fprintf(&b, `<tr2:Options GovLengthRange="%d %d" FrameRatesSupported="%d" ProfilesSupported="Baseline" ConstantBitRateSupported="false"><tt:Encoding>H264</tt:Encoding><tt:QualityRange><tt:Min>5</tt:Min><tt:Max>5</tt:Max></tt:QualityRange><tt:ResolutionsAvailable>%s</tt:ResolutionsAvailable><tt:BitrateRange><tt:Min>%d</tt:Min><tt:Max>%d</tt:Max></tt:BitrateRange></tr2:Options>`, p.FPS, p.FPS, p.FPS, res, p.BitrateKbps, p.BitrateKbps)
		} else {
			fmt.Fprintf(&b, "<tt:ResolutionsAvailable>%s</tt:ResolutionsAvailable>", res)
			lo, hi = min(lo, p.FPS), max(hi, p.FPS)
		}
	}
	if v2 {
		return b.String()
	}
	rates := fmt.Sprintf(`<tt:Min>%d</tt:Min><tt:Max>%d</tt:Max>`, lo, hi)
	return `<trt:Options><tt:QualityRange><tt:Min>5</tt:Min><tt:Max>5</tt:Max></tt:QualityRange><tt:H264>` + b.String() + `<tt:GovLengthRange>` + rates + `</tt:GovLengthRange><tt:FrameRateRange>` + rates + `</tt:FrameRateRange><tt:EncodingIntervalRange><tt:Min>1</tt:Min><tt:Max>1</tt:Max></tt:EncodingIntervalRange><tt:H264ProfilesSupported>Baseline</tt:H264ProfilesSupported></tt:H264></trt:Options>`
}

// Trace only authenticated, resolved profile selections. Never log SOAP
// envelopes, raw selectors, account details or stream URLs.
func traceProfiles(v2 bool, operation string, profiles []Profile) {
	if os.Getenv("ROSETTA_CAM_TRACE_PROFILES") != "1" {
		return
	}
	version := 1
	if v2 {
		version = 2
	}
	tokens := make([]string, len(profiles))
	for i, p := range profiles {
		tokens[i] = p.Token
	}
	log.Printf("profile trace ONVIF SOAP1.2 Media%d %s profiles=%q", version, operation, tokens)
}

func (h *Handler) media(op operation, v2 bool) (string, string) {
	prefix := "trt"
	if v2 {
		prefix = "tr2"
	}
	// Media2 GetProfiles uses Token. URI and compatibility requests use
	// ProfileToken. A missing selector means all for lists, main for a URI.
	token := op.ProfileToken
	if op.Token != "" {
		if token != "" && token != op.Token {
			return "", "NoProfile"
		}
		token = op.Token
	}
	// Keep the source, rates and encoder options consistent for this reply.
	h.profilesMu.RLock()
	defer h.profilesMu.RUnlock()
	profiles := h.cfg.Profiles
	if token != "" {
		p, ok := h.profile(token)
		if !ok {
			return "", "NoProfile"
		}
		profiles = []Profile{p}
	}
	name := op.XMLName.Local
	if key := op.ConfigurationToken; key != "" {
		if strings.Contains(name, "VideoEncoderConfiguration") {
			i := slices.IndexFunc(profiles, func(p Profile) bool { return p.encoderToken() == key })
			if i < 0 {
				return "", "NoConfig"
			}
			profiles = profiles[i : i+1]
		} else if key != "source" {
			return "", "NoConfig"
		}
	}
	source := h.videoSource()
	var value string
	switch name {
	case "GetServiceCapabilities":
		value = h.mediaCapabilities(v2)
	case "GetVideoSources":
		value = fmt.Sprintf(`<%s:VideoSources token="source"><tt:Framerate>%d</tt:Framerate><tt:Resolution>%s</tt:Resolution></%s:VideoSources>`, prefix, source.fps, resolution(source.width, source.height), prefix)
	case "GetProfile", "GetProfiles":
		tag := prefix + ":Profiles"
		if name == "GetProfile" {
			tag = prefix + ":Profile"
			profiles = profiles[:1]
		}
		traceProfiles(v2, name, profiles)
		var b strings.Builder
		for _, p := range profiles {
			b.WriteString(p.profileXML(tag, source, v2, op.Type))
		}
		value = b.String()
	case "GetVideoSourceConfiguration":
		value = source.config(prefix + ":Configuration")
	case "GetVideoSourceConfigurations", "GetCompatibleVideoSourceConfigurations":
		value = source.config(prefix + ":Configurations")
	case "GetVideoSourceConfigurationOptions":
		value = source.options(prefix)
	case "GetVideoEncoderConfiguration":
		value = profiles[0].encoder(prefix+":Configuration", v2)
	case "GetVideoEncoderConfigurations", "GetCompatibleVideoEncoderConfigurations":
		var b strings.Builder
		for _, p := range profiles {
			b.WriteString(p.encoder(prefix+":Configurations", v2))
		}
		value = b.String()
	case "GetVideoEncoderConfigurationOptions":
		value = encoderOptions(profiles, v2)
	case "GetGuaranteedNumberOfVideoEncoderInstances":
		value = fmt.Sprintf(`<trt:TotalNumber>%d</trt:TotalNumber><trt:H264>%d</trt:H264>`, source.uses, source.uses)
	case "GetVideoEncoderInstances":
		value = fmt.Sprintf(`<tr2:Info><tr2:Codec><tr2:Encoding>H264</tr2:Encoding><tr2:Number>%d</tr2:Number></tr2:Codec><tr2:Total>%d</tr2:Total></tr2:Info>`, source.uses, source.uses)
	case "GetStreamUri", "GetSnapshotUri":
		p := profiles[0]
		uri := p.StreamURL
		if name == "GetSnapshotUri" {
			uri = h.cfg.BaseURL + "/snapshot.jpg"
			if p.Token != h.cfg.Profiles[0].Token {
				uri += "?profile=" + url.QueryEscape(p.Token)
			}
		} else {
			traceProfiles(v2, "GetStreamUri", profiles[:1])
		}
		if v2 {
			value = "<tr2:Uri>" + escape(uri) + "</tr2:Uri>"
		} else {
			value = `<trt:MediaUri><tt:Uri>` + escape(uri) + `</tt:Uri><tt:InvalidAfterConnect>false</tt:InvalidAfterConnect><tt:InvalidAfterReboot>false</tt:InvalidAfterReboot><tt:Timeout>PT0S</tt:Timeout></trt:MediaUri>`
		}
	case "GetAudioSources", "GetAudioSourceConfigurations", "GetAudioEncoderConfigurations", "GetMetadataConfigurations":
		// No audio or metadata tracks are advertised.
	default:
		return "", "ActionNotSupported"
	}
	return wrap(prefix, name, value), ""
}
