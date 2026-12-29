package discovery

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestRequests(t *testing.T) {
	d := Device{UUID: "00000000-0000-4000-8000-000000000001", Name: "Yard & Gate", DeviceURL: "http://192.0.2.1:8080/onvif/device_service"}
	for _, tt := range []struct{ op, action string }{
		{"<Probe/>", "ProbeMatches"},
		{"<Probe><Types>dn:NetworkVideoTransmitter</Types></Probe>", "ProbeMatches"},
		{"<Probe><Scopes>onvif://www.onvif.org/type</Scopes></Probe>", "ProbeMatches"},
		{"<Probe><Scopes>onvif://www.onvif.org/other</Scopes></Probe>", ""},
		{"<Probe><Types>p:Printer</Types></Probe>", ""},
		{"<Resolve><EndpointReference><Address>urn:uuid:" + d.UUID + "</Address></EndpointReference></Resolve>", "ResolveMatches"},
		{"<Resolve/>", ""},
		{"<Hello/>", ""},
		{"<malformed", ""},
	} {
		data := []byte(`<Envelope xmlns="` + ws + `"><Header><MessageID>test&amp;id</MessageID></Header><Body>` + tt.op + `</Body></Envelope>`)
		out := d.reply(data, 42, 1)
		if tt.action == "" {
			if out != nil {
				t.Errorf("unexpected reply %s", out)
			}
			continue
		}
		var reply struct {
			Action string `xml:"Header>Action"`
			ID     string `xml:"Header>RelatesTo"`
		}
		if err := xml.Unmarshal(out, &reply); err != nil || reply.ID != "test&id" || reply.Action != ws+"/"+tt.action || !strings.Contains(string(out), d.DeviceURL) || !strings.Contains(string(out), d.UUID) {
			t.Errorf("%s: %v, %s", tt.op, err, out)
		}
	}
}
