package onvif

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func testConfig() Config {
	return Config{
		ID: "yard", Name: "Back <gate> & yard", MAC: "02:aa:bb:00:00:01", Host: "192.0.2.30", UUID: "4f233453-018e-46b7-9f3d-9b0300321ecd",
		BaseURL: "http://192.0.2.30:8443", StreamURL: "rtsp://192.0.2.30:8554/yard", Username: "viewer", Password: "example-password",
		Width: 1280, Height: 720, FPS: 10, BitrateKbps: 1500, Snapshot: func() []byte { return []byte("jpeg bytes") },
	}
}
func request(h *Handler, method, path, body, auth string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "different.local"
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func token(cfg Config, now time.Time) string {
	nonce := randomID()
	at := stamp(now)
	hash := sha1.Sum([]byte(nonce + at + cfg.Password))
	return fmt.Sprintf(`<se:Security xmlns:se="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd">
<se:UsernameToken><se:Username>%s</se:Username><se:Nonce>%s</se:Nonce>
<se:Password Type="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest">%s</se:Password>
<u:Created xmlns:u="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">%s</u:Created></se:UsernameToken></se:Security>`, cfg.Username, base64.StdEncoding.EncodeToString([]byte(nonce)), base64.StdEncoding.EncodeToString(hash[:]), at)
}
func soap(operation, security string) string {
	return `<env:Envelope xmlns:env="http://www.w3.org/2003/05/soap-envelope"><env:Header><a:MessageID xmlns:a="http://www.w3.org/2005/08/addressing">urn:uuid:abc</a:MessageID>` + security + `</env:Header><env:Body>` + operation + `</env:Body></env:Envelope>`
}
func call(t *testing.T, h *Handler, path, operation string, code int) string {
	t.Helper()
	w := request(h, "POST", path, soap(operation, token(h.cfg, time.Now())), "")
	body := w.Body.String()
	if w.Code != code {
		t.Fatalf("%s status %d: %s", operation, w.Code, body)
	}
	var e struct {
		Action  string `xml:"Header>Action"`
		Relates string `xml:"Header>RelatesTo"`
	}
	if err := xml.Unmarshal([]byte(body), &e); err != nil || e.Action == "" || e.Relates != "urn:uuid:abc" {
		t.Fatalf("bad SOAP response: %s (%v)", body, err)
	}
	if strings.Contains(body, "different.local") || strings.Contains(body, h.cfg.Password) {
		t.Fatal("leaked untrusted host or credentials")
	}
	return body
}
func TestCameraServices(t *testing.T) {
	h := New(testConfig())
	for _, tc := range []struct{ service, op, want string }{
		{"device", "<GetDeviceInformation/>", "<tds:SerialNumber>yard"},
		{"device", "<GetScopes/>", "onvif://www.onvif.org/type/video_encoder"},
		{"device", "<GetHostname/>", "<tt:Name>192.0.2.30"},
		{"device", "<GetEndpointReference/>", "urn:uuid:" + h.cfg.UUID},
		{"device", "<GetNetworkProtocols/>", "<tt:Port>8554"},
		{"device", "<GetNetworkInterfaces/>", "02:AA:BB:00:00:01"},
		{"device", "<GetServiceCapabilities/>", `HttpDigest="true"`},
		{"device", "<GetServices><IncludeCapability>true</IncludeCapability></GetServices>", "<tr2:Capabilities"},
		{"device", "<GetCapabilities><Category>All</Category></GetCapabilities>", "http://192.0.2.30:8443/onvif/events_service"},
		{"device", `<m:GetProfiles xmlns:m="http://www.onvif.org/ver10/media/wsdl"/>`, `<trt:Profiles token="main"`},
		{"media", `<GetProfiles/>`, "Back &lt;gate&gt; &amp; yard"},
		{"media", "<GetProfile><ProfileToken>main</ProfileToken></GetProfile>", "<tt:Width>1280"},
		{"media", "<GetVideoSources/>", "<tt:Framerate>10"},
		{"media", "<GetVideoEncoderConfigurations/>", "<tt:BitrateLimit>1500"},
		{"media", "<GetVideoEncoderConfigurationOptions/>", "<tt:H264ProfilesSupported>Baseline"},
		{"media", "<GetVideoSourceConfigurations/>", `width="1280"`},
		{"media", "<GetSnapshotUri/>", "<tt:Uri>http://192.0.2.30:8443/snapshot.jpg"},
		{"media", "<GetStreamUri/>", "<tt:Uri>" + h.cfg.StreamURL},
		{"media2", "<GetProfiles><Type>All</Type></GetProfiles>", "<tr2:Configurations>"},
		{"media2", "<GetStreamUri/>", "<tr2:Uri>" + h.cfg.StreamURL},
		{"media2", "<GetVideoEncoderConfigurationOptions/>", `ProfilesSupported="Baseline"`},
		{"events", "<GetServiceCapabilities/>", `WSPullPointSupport="true"`},
		{"events", "<GetEventProperties/>", "<MotionAlarm "},
		{"events", "<GetEventProperties/>", "<tev:MessageContentFilterDialect/>"},
	} {
		s := call(t, h, "/onvif/"+tc.service+"_service", tc.op, 200)
		if !strings.Contains(s, tc.want) {
			t.Errorf("%s missing %s: %s", tc.op, tc.want, s)
		}
	}
	for _, op := range []string{"<GetProfile><ProfileToken>bogus</ProfileToken></GetProfile>", "<SetVideoEncoderConfiguration/>"} {
		if !strings.Contains(call(t, h, "/onvif/media_service", op, 500), "<s:Fault>") {
			t.Error("expected fault")
		}
	}
}

func TestUsernameToken(t *testing.T) {
	h := New(testConfig())
	post := func(op, auth string) int { return request(h, "POST", "/onvif/device_service", soap(op, auth), "").Code }
	const op = "<GetCapabilities/>"
	if post("<GetSystemDateAndTime/>", "") != 200 || post(op, "") != 401 {
		t.Fatal("anonymous access")
	}
	bad := h.cfg
	bad.Password = "wrong"
	for _, badToken := range []string{token(bad, time.Now()), token(h.cfg, time.Now().Add(10*time.Minute)), token(h.cfg, time.Now().Add(-6*time.Minute)), strings.Replace(token(h.cfg, time.Now()), "#PasswordDigest", "#PasswordText", 1)} {
		if post(op, badToken) != 401 {
			t.Fatal("bad token accepted")
		}
	}
	auth := token(h.cfg, time.Now())
	if post(op, auth) != 200 || post(op, auth) != 401 {
		t.Fatal("token replay handling")
	}
}

func TestHTTPDigest(t *testing.T) {
	cfg := testConfig()
	h := New(cfg)
	path := "/snapshot.jpg"
	get := func(auth string) *httptest.ResponseRecorder { return request(h, "GET", path, "", auth) }
	w := get("")
	nonce := regexp.MustCompile(`nonce="([^"]+)"`).FindStringSubmatch(w.Header().Get("WWW-Authenticate"))
	if w.Code != 401 || len(nonce) != 2 {
		t.Fatal("missing digest challenge")
	}
	auth := func(uri, nc string) string {
		ha1 := md5hex("viewer:Rosetta Cam:" + cfg.Password)
		ha2 := md5hex("GET:" + uri)
		digest := md5hex(ha1 + ":" + nonce[1] + ":" + nc + ":abcdef:auth:" + ha2)
		return fmt.Sprintf(`Digest username="viewer", realm="Rosetta Cam", nonce="%s", uri="%s", algorithm=MD5, qop=auth, nc=%s, cnonce="abcdef", response="%s"`, nonce[1], uri, nc, digest)
	}
	a := auth(path, "00000001")
	if w := get(a); w.Code != 200 || w.Body.String() != "jpeg bytes" || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("snapshot %d", w.Code)
	}
	if get(a).Code != 401 || get(auth("/other", "00000002")).Code != 401 || get(auth(path, "00000002")).Code != 200 {
		t.Fatal("digest nonce count or URI mismatch")
	}
	if get(auth(path, "00000003")+`, qop="auth"`).Code != 401 {
		t.Fatal("duplicate parameter")
	}
	h.auth.challenges[nonce[1]].expires = time.Now().Add(-time.Second)
	if get(auth(path, "00000004")).Code != 401 {
		t.Fatal("expired nonce")
	}
}

func TestHTTPDigestEmptyPostProbe(t *testing.T) {
	h := New(testConfig())
	const path = "/onvif/device_service"
	probe := request(h, "POST", path, "", "")
	fields := digestFields(probe.Header().Get("WWW-Authenticate"))
	if probe.Code != 401 || fields["nonce"] == "" {
		t.Fatal("empty POST should receive digest challenge")
	}
	ha1 := md5hex("viewer:Rosetta Cam:" + h.cfg.Password)
	ha2 := md5hex("POST:" + path)
	digest := md5hex(ha1 + ":" + fields["nonce"] + ":00000001:abcdef:auth:" + ha2)
	auth := fmt.Sprintf(`Digest username="viewer", realm="Rosetta Cam", nonce="%s", uri="%s", qop=auth, nc=00000001, cnonce="abcdef", response="%s"`, fields["nonce"], path, digest)
	response := request(h, "POST", path, soap("<GetDeviceInformation/>", ""), auth)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "GetDeviceInformationResponse") {
		t.Fatal("authenticated SOAP POST failed", response.Code)
	}
}

func TestRejectMalformed(t *testing.T) {
	h := New(testConfig())
	const path = "/onvif/device_service"
	for _, body := range []string{"garbage", soap("<A/><B/>", ""), soap("<a/>", "") + soap("<b/>", ""), "<!DOCTYPE bad>" + soap("<A/>", ""), soap(strings.Repeat("<n>", 40)+strings.Repeat("</n>", 40), "")} {
		if got := request(h, "POST", path, body, "").Code; got != 400 {
			t.Errorf("bad SOAP: got %d", got)
		}
	}
	if request(h, "POST", path, strings.Repeat("x", maxRequest+1), "").Code != 413 || request(h, "GET", path, "", "").Code != 405 || request(h, "POST", "/other", "", "").Code != 404 {
		t.Fatal("method, route or size")
	}
	if request(New(Config{}), "GET", "/snapshot.jpg", "", "").Code != 503 {
		t.Fatal("unconfigured camera should fail closed")
	}
}
