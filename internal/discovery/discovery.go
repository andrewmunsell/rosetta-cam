// Package discovery responds to ONVIF WS-Discovery probes on one IPv4
// multicast interface. The control and media services use separate TCP ports.
package discovery

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

const (
	ws   = "http://schemas.xmlsoap.org/ws/2005/04/discovery"
	addr = "http://schemas.xmlsoap.org/ws/2004/08/addressing"
)

type Device struct {
	UUID, Name, DeviceURL string
}

type envelope struct {
	ID   string `xml:"Header>MessageID"`
	Body struct {
		Operation struct {
			XMLName xml.Name
			Types   string
			Scopes  string
			Address string `xml:"EndpointReference>Address"`
		} `xml:",any"`
	}
}

func escape(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (d Device) reply(pkt []byte, instance, seq int64) []byte {
	var e envelope
	if xml.Unmarshal(pkt, &e) != nil || e.ID == "" || len(e.ID) > 256 {
		return nil
	}
	op := e.Body.Operation
	if op.XMLName.Space != ws {
		return nil
	}
	scopes := []string{"onvif://www.onvif.org/type/video_encoder", "onvif://www.onvif.org/hardware/RosettaCam", "onvif://www.onvif.org/name/" + url.PathEscape(d.Name)}
	endpoint := "urn:uuid:" + d.UUID
	fields := fmt.Sprintf(`<a:EndpointReference><a:Address>%s</a:Address></a:EndpointReference><d:Types>dn:NetworkVideoTransmitter tds:Device</d:Types><d:Scopes>%s</d:Scopes><d:XAddrs>%s</d:XAddrs><d:MetadataVersion>1</d:MetadataVersion>`, escape(endpoint), escape(strings.Join(scopes, " ")), escape(d.DeviceURL))
	var body, action string
	switch op.XMLName.Local {
	case "Probe":
		for _, t := range strings.Fields(op.Types) {
			local := t[strings.LastIndex(t, ":")+1:]
			if local != "NetworkVideoTransmitter" && local != "Device" {
				return nil
			}
		}
		for _, s := range strings.Fields(op.Scopes) {
			match := false
			for _, actual := range scopes {
				if s == actual || strings.HasPrefix(actual, strings.TrimSuffix(s, "/")+"/") {
					match = true
					break
				}
			}
			if !match {
				return nil
			}
		}
		action = "ProbeMatches"
		body = "<d:ProbeMatches><d:ProbeMatch>" + fields + "</d:ProbeMatch></d:ProbeMatches>"
	case "Resolve":
		if op.Address != endpoint {
			return nil
		}
		action = "ResolveMatches"
		body = "<d:ResolveMatches><d:ResolveMatch>" + fields + "</d:ResolveMatch></d:ResolveMatches>"
	default:
		return nil
	}
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&15 | 64
	id[8] = id[8]&63 | 128
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:a="%s" xmlns:d="%s" xmlns:dn="http://www.onvif.org/ver10/network/wsdl" xmlns:tds="http://www.onvif.org/ver10/device/wsdl">
<s:Header><a:MessageID>urn:uuid:%x-%x-%x-%x-%x</a:MessageID><a:RelatesTo>%s</a:RelatesTo><a:To>%s/role/anonymous</a:To><a:Action>%s/%s</a:Action><d:AppSequence InstanceId="%d" MessageNumber="%d"/></s:Header>
<s:Body>%s</s:Body></s:Envelope>`, addr, ws, id[:4], id[4:6], id[6:8], id[8:10], id[10:], escape(e.ID), addr, ws, action, instance, seq, body)
}

// Run only responds to requests. It never initiates a connection to an NVR.
func (d Device) Run(ctx context.Context, iface string) error {
	nic, err := net.InterfaceByName(iface)
	if err != nil {
		return err
	}
	conn, err := net.ListenMulticastUDP("udp4", nic, &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 3702})
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	instance := time.Now().Unix()
	var seq int64
	var next time.Time
	var buf [8192]byte
	for {
		n, peer, err := conn.ReadFromUDP(buf[:])
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if n == len(buf) || peer.Port == 0 || peer.IP.IsUnspecified() || peer.IP.IsMulticast() || time.Now().Before(next) {
			continue
		}
		if out := d.reply(buf[:n], instance, seq+1); out != nil {
			seq++
			next = time.Now().Add(50 * time.Millisecond)
			// A failed datagram must not interrupt recording.
			_, _ = conn.WriteToUDP(out, peer)
		}
	}
}
