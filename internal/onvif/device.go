package onvif

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const deviceCaps = `<tds:Capabilities><tds:Network IPFilter="false" ZeroConfiguration="false" IPVersion6="false" DynDNS="false"/>
<tds:Security UsernameToken="true" HttpDigest="true" TLS1.2="false"/>
<tds:System DiscoveryResolve="false" DiscoveryBye="false" RemoteDiscovery="false" SystemBackup="false" SystemLogging="false" HttpFirmwareUpgrade="false" NetworkConfigNotSupported="true" UserConfigNotSupported="true"/></tds:Capabilities>`

func (h *Handler) device(op operation) string {
	c := h.cfg
	base := escape(c.BaseURL)
	var value string
	switch op.XMLName.Local {
	case "GetSystemDateAndTime":
		t := time.Now().UTC()
		value = fmt.Sprintf(`<tds:SystemDateAndTime><tt:DateTimeType>Manual</tt:DateTimeType><tt:DaylightSavings>false</tt:DaylightSavings>
<tt:TimeZone><tt:TZ>UTC0</tt:TZ></tt:TimeZone><tt:UTCDateTime>
<tt:Time><tt:Hour>%d</tt:Hour><tt:Minute>%d</tt:Minute><tt:Second>%d</tt:Second></tt:Time>
<tt:Date><tt:Year>%d</tt:Year><tt:Month>%d</tt:Month><tt:Day>%d</tt:Day></tt:Date>
</tt:UTCDateTime></tds:SystemDateAndTime>`, t.Hour(), t.Minute(), t.Second(), t.Year(), t.Month(), t.Day())
	case "GetEndpointReference":
		value = "<tds:GUID>urn:uuid:" + escape(c.UUID) + "</tds:GUID>"
	case "GetDeviceInformation":
		value = fmt.Sprintf(`<tds:Manufacturer>Rosetta Cam</tds:Manufacturer><tds:Model>%s</tds:Model><tds:FirmwareVersion>0.1.0</tds:FirmwareVersion><tds:SerialNumber>%s</tds:SerialNumber><tds:HardwareId>%s</tds:HardwareId>`, escape(c.Name), escape(c.ID), escape(c.UUID))
	case "GetScopes":
		for _, scope := range []string{"type/video_encoder", "hardware/RosettaCam", "name/" + url.PathEscape(c.Name)} {
			value += "<tds:Scopes><tt:ScopeDef>Fixed</tt:ScopeDef><tt:ScopeItem>onvif://www.onvif.org/" + escape(scope) + "</tt:ScopeItem></tds:Scopes>"
		}
	case "GetServiceCapabilities":
		value = deviceCaps
	case "GetServices":
		for _, svc := range []struct {
			ns, path, cap string
			major, minor  int
		}{
			{deviceNS, "device_service", deviceCaps, 2, 6},
			{mediaNS, "media_service", h.mediaCapabilities(false), 2, 6},
			{media2NS, "media2_service", h.mediaCapabilities(true), 2, 0},
			{eventsNS, "events_service", eventCaps, 2, 6},
		} {
			caps := ""
			if op.IncludeCapability {
				caps = "<tds:Capabilities>" + svc.cap + "</tds:Capabilities>"
			}
			value += fmt.Sprintf(`<tds:Service><tds:Namespace>%s</tds:Namespace><tds:XAddr>%s/onvif/%s</tds:XAddr>%s<tds:Version><tt:Major>%d</tt:Major><tt:Minor>%d</tt:Minor></tds:Version></tds:Service>`, svc.ns, base, svc.path, caps, svc.major, svc.minor)
		}
	case "GetCapabilities":
		all := len(op.Category) == 0 || slices.Contains(op.Category, "All")
		value = "<tds:Capabilities>"
		if all || slices.Contains(op.Category, "Device") {
			value += `<tt:Device><tt:XAddr>` + base + `/onvif/device_service</tt:XAddr>
<tt:Network><tt:IPFilter>false</tt:IPFilter><tt:ZeroConfiguration>false</tt:ZeroConfiguration><tt:IPVersion6>false</tt:IPVersion6><tt:DynDNS>false</tt:DynDNS></tt:Network>
<tt:System><tt:DiscoveryResolve>false</tt:DiscoveryResolve><tt:DiscoveryBye>false</tt:DiscoveryBye><tt:RemoteDiscovery>false</tt:RemoteDiscovery><tt:SystemBackup>false</tt:SystemBackup><tt:SystemLogging>false</tt:SystemLogging><tt:FirmwareUpgrade>false</tt:FirmwareUpgrade><tt:SupportedVersions><tt:Major>2</tt:Major><tt:Minor>6</tt:Minor></tt:SupportedVersions></tt:System>
<tt:Security><tt:TLS1.1>false</tt:TLS1.1><tt:TLS1.2>false</tt:TLS1.2><tt:OnboardKeyGeneration>false</tt:OnboardKeyGeneration><tt:AccessPolicyConfig>false</tt:AccessPolicyConfig><tt:X.509Token>false</tt:X.509Token><tt:SAMLToken>false</tt:SAMLToken><tt:KerberosToken>false</tt:KerberosToken><tt:RELToken>false</tt:RELToken></tt:Security></tt:Device>`
		}
		if all || slices.Contains(op.Category, "Events") {
			value += `<tt:Events><tt:XAddr>` + base + `/onvif/events_service</tt:XAddr><tt:WSSubscriptionPolicySupport>false</tt:WSSubscriptionPolicySupport><tt:WSPullPointSupport>true</tt:WSPullPointSupport><tt:WSPausableSubscriptionManagerInterfaceSupport>false</tt:WSPausableSubscriptionManagerInterfaceSupport></tt:Events>`
		}
		if all || slices.Contains(op.Category, "Media") {
			value += `<tt:Media><tt:XAddr>` + base + `/onvif/media_service</tt:XAddr><tt:StreamingCapabilities><tt:RTPMulticast>false</tt:RTPMulticast><tt:RTP_TCP>false</tt:RTP_TCP><tt:RTP_RTSP_TCP>true</tt:RTP_RTSP_TCP></tt:StreamingCapabilities><tt:Extension><tt:ProfileCapabilities><tt:MaximumNumberOfProfiles>` + strconv.Itoa(len(c.Profiles)) + `</tt:MaximumNumberOfProfiles></tt:ProfileCapabilities></tt:Extension></tt:Media>`
		}
		value += "</tds:Capabilities>"
	case "GetHostname":
		value = "<tds:HostnameInformation><tt:FromDHCP>false</tt:FromDHCP><tt:Name>" + escape(c.Host) + "</tt:Name></tds:HostnameInformation>"
	case "GetNetworkInterfaces":
		value = `<tds:NetworkInterfaces token="eth0"><tt:Enabled>true</tt:Enabled><tt:Info><tt:Name>eth0</tt:Name><tt:HwAddress>` + escape(strings.ToUpper(c.MAC)) + `</tt:HwAddress><tt:MTU>1500</tt:MTU></tt:Info>`
		if net.ParseIP(c.Host).To4() != nil {
			value += `<tt:IPv4><tt:Enabled>true</tt:Enabled><tt:Config><tt:Manual><tt:Address>` + escape(c.Host) + `</tt:Address><tt:PrefixLength>32</tt:PrefixLength></tt:Manual><tt:DHCP>false</tt:DHCP></tt:Config></tt:IPv4>`
		}
		value += "</tds:NetworkInterfaces>"
	case "GetNetworkProtocols":
		for _, proto := range []struct {
			name, addr string
			port       int
		}{{"HTTP", c.BaseURL, 80}, {"RTSP", c.Profiles[0].StreamURL, 554}} {
			if u, err := url.Parse(proto.addr); err == nil && u.Port() != "" {
				proto.port, _ = strconv.Atoi(u.Port())
			}
			value += fmt.Sprintf(`<tds:NetworkProtocols><tt:Name>%s</tt:Name><tt:Enabled>true</tt:Enabled><tt:Port>%d</tt:Port></tds:NetworkProtocols>`, proto.name, proto.port)
		}
	default:
		return ""
	}
	return wrap("tds", op.XMLName.Local, value)
}
func wrap(prefix, name, body string) string {
	tag := prefix + ":" + name + "Response"
	return "<" + tag + ">" + body + "</" + tag + ">"
}
