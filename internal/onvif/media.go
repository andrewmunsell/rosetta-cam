package onvif

import "fmt"

const (
	mediaCaps  = `<trt:Capabilities SnapshotUri="true"><trt:ProfileCapabilities MaximumNumberOfProfiles="1"/><trt:StreamingCapabilities RTPMulticast="false" RTP_TCP="false" RTP_RTSP_TCP="true"/></trt:Capabilities>`
	media2Caps = `<tr2:Capabilities SnapshotUri="true"><tr2:ProfileCapabilities MaximumNumberOfProfiles="1" ConfigurationsSupported="VideoSource VideoEncoder"/><tr2:StreamingCapabilities RTSPStreaming="true" RTPMulticast="false" RTP_RTSP_TCP="true"/></tr2:Capabilities>`
)

func (h *Handler) media(op operation, v2 bool) (string, string) {
	c := h.cfg
	prefix := "trt"
	if v2 {
		prefix = "tr2"
	}
	if op.ProfileToken != "" && op.ProfileToken != "main" || op.Token != "" && op.Token != "main" {
		return "", "NoProfile"
	}
	resolution := fmt.Sprintf(`<tt:Width>%d</tt:Width><tt:Height>%d</tt:Height>`, c.Width, c.Height)
	source := fmt.Sprintf(`<tt:Name>Source</tt:Name><tt:UseCount>1</tt:UseCount><tt:SourceToken>source</tt:SourceToken><tt:Bounds x="0" y="0" width="%d" height="%d"/>`, c.Width, c.Height)
	encoder := `<tt:Name>H264</tt:Name><tt:UseCount>1</tt:UseCount><tt:Encoding>H264</tt:Encoding><tt:Resolution>` + resolution + `</tt:Resolution>`
	if v2 {
		encoder += fmt.Sprintf(`<tt:RateControl ConstantBitRate="false"><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl><tt:Quality>5</tt:Quality>`, c.FPS, c.BitrateKbps)
	} else {
		encoder += fmt.Sprintf(`<tt:Quality>5</tt:Quality><tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl><tt:H264><tt:GovLength>%d</tt:GovLength><tt:H264Profile>Baseline</tt:H264Profile></tt:H264>
<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address><tt:Port>0</tt:Port><tt:TTL>1</tt:TTL><tt:AutoStart>false</tt:AutoStart></tt:Multicast><tt:SessionTimeout>PT60S</tt:SessionTimeout>`, c.FPS, c.BitrateKbps, c.FPS)
	}
	config := func(tag string, video bool) string {
		token, body, attrs := "source", source, ""
		if video {
			token, body = "encoder", encoder
			if v2 {
				attrs = fmt.Sprintf(` GovLength="%d" Profile="Baseline"`, c.FPS)
			}
		}
		return fmt.Sprintf(`<%s token="%s"%s>%s</%s>`, tag, token, attrs, body, tag)
	}
	var value string
	switch op.XMLName.Local {
	case "GetServiceCapabilities":
		value = mediaCaps
		if v2 {
			value = media2Caps
		}
	case "GetVideoSources":
		value = fmt.Sprintf(`<%s:VideoSources token="source"><tt:Framerate>%d</tt:Framerate><tt:Resolution>%s</tt:Resolution></%s:VideoSources>`, prefix, c.FPS, resolution, prefix)
	case "GetProfile", "GetProfiles":
		tag := prefix + ":Profiles"
		if op.XMLName.Local == "GetProfile" {
			tag = prefix + ":Profile"
		}
		content := "<tt:Name>" + escape(c.Name) + "</tt:Name>" + config("tt:VideoSourceConfiguration", false) + config("tt:VideoEncoderConfiguration", true)
		if v2 {
			content = "<tr2:Name>" + escape(c.Name) + "</tr2:Name><tr2:Configurations>" + config("tr2:VideoSource", false) + config("tr2:VideoEncoder", true) + "</tr2:Configurations>"
		}
		value = `<` + tag + ` token="main" fixed="true">` + content + "</" + tag + ">"
	case "GetVideoEncoderConfiguration", "GetVideoSourceConfiguration", "GetVideoEncoderConfigurations", "GetVideoSourceConfigurations", "GetCompatibleVideoEncoderConfigurations", "GetCompatibleVideoSourceConfigurations":
		single := op.XMLName.Local == "GetVideoEncoderConfiguration" || op.XMLName.Local == "GetVideoSourceConfiguration"
		video := op.XMLName.Local == "GetVideoEncoderConfiguration" || op.XMLName.Local == "GetVideoEncoderConfigurations" || op.XMLName.Local == "GetCompatibleVideoEncoderConfigurations"
		if token := op.ConfigurationToken; token != "" && ((video && token != "encoder") || (!video && token != "source")) {
			return "", "NoConfig"
		}
		tag := prefix + ":Configurations"
		if single {
			tag = prefix + ":Configuration"
		}
		value = config(tag, video)
	case "GetVideoEncoderConfigurationOptions":
		if v2 {
			value = fmt.Sprintf(`<tr2:Options GovLengthRange="%d %d" FrameRatesSupported="%d" ProfilesSupported="Baseline" ConstantBitRateSupported="false"><tt:Encoding>H264</tt:Encoding><tt:QualityRange><tt:Min>5</tt:Min><tt:Max>5</tt:Max></tt:QualityRange><tt:ResolutionsAvailable>%s</tt:ResolutionsAvailable><tt:BitrateRange><tt:Min>%d</tt:Min><tt:Max>%d</tt:Max></tt:BitrateRange></tr2:Options>`, c.FPS, c.FPS, c.FPS, resolution, c.BitrateKbps, c.BitrateKbps)
		} else {
			rate := fmt.Sprintf(`<tt:Min>%d</tt:Min><tt:Max>%d</tt:Max>`, c.FPS, c.FPS)
			value = `<trt:Options><tt:QualityRange><tt:Min>5</tt:Min><tt:Max>5</tt:Max></tt:QualityRange><tt:H264><tt:ResolutionsAvailable>` + resolution + `</tt:ResolutionsAvailable><tt:GovLengthRange>` + rate + `</tt:GovLengthRange><tt:FrameRateRange>` + rate + `</tt:FrameRateRange><tt:EncodingIntervalRange><tt:Min>1</tt:Min><tt:Max>1</tt:Max></tt:EncodingIntervalRange><tt:H264ProfilesSupported>Baseline</tt:H264ProfilesSupported></tt:H264></trt:Options>`
		}
	case "GetStreamUri", "GetSnapshotUri":
		uri := escape(c.StreamURL)
		if op.XMLName.Local == "GetSnapshotUri" {
			uri = escape(c.BaseURL) + "/snapshot.jpg"
		}
		if v2 {
			value = "<tr2:Uri>" + uri + "</tr2:Uri>"
		} else {
			value = `<trt:MediaUri><tt:Uri>` + uri + `</tt:Uri><tt:InvalidAfterConnect>false</tt:InvalidAfterConnect><tt:InvalidAfterReboot>false</tt:InvalidAfterReboot><tt:Timeout>PT0S</tt:Timeout></trt:MediaUri>`
		}
	case "GetAudioSources", "GetAudioSourceConfigurations", "GetAudioEncoderConfigurations", "GetMetadataConfigurations":
		// No audio or metadata tracks are advertised.
	default:
		return "", "ActionNotSupported"
	}
	return wrap(prefix, op.XMLName.Local, value), ""
}
