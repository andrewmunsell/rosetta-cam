package onvif

import (
	"encoding/xml"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
)

func TestProfileTrace(t *testing.T) {
	var out strings.Builder
	defer log.SetOutput(log.Writer())
	defer log.SetFlags(log.Flags())
	log.SetOutput(&out)
	log.SetFlags(0)
	const media = "/onvif/media_service"
	const media2 = "/onvif/media2_service"
	h := New(multiConfig())
	t.Setenv("ROSETTA_CAM_TRACE_PROFILES", "")
	call(t, h, media, "<GetProfiles/>", 200)
	t.Setenv("ROSETTA_CAM_TRACE_PROFILES", "1")
	request(h, "POST", media, soap("<GetProfiles/>", ""), "")
	call(t, h, media, "<GetStreamUri><ProfileToken>untrusted</ProfileToken></GetStreamUri>", 500)
	call(t, h, media, "<GetSnapshotUri/>", 200)
	call(t, h, media2, "<GetProfiles><Type>untrusted</Type></GetProfiles>", 200)
	call(t, h, media, "<GetProfile><ProfileToken>high</ProfileToken></GetProfile>", 200)
	call(t, h, media2, "<GetStreamUri><ProfileToken>low</ProfileToken></GetStreamUri>", 200)
	call(t, h, media, "<GetStreamUri/>", 200)
	const want = `profile trace ONVIF SOAP1.2 Media2 GetProfiles profiles=["main" "high" "low"]
profile trace ONVIF SOAP1.2 Media1 GetProfile profiles=["high"]
profile trace ONVIF SOAP1.2 Media2 GetStreamUri profiles=["low"]
profile trace ONVIF SOAP1.2 Media1 GetStreamUri profiles=["main"]
`
	if out.String() != want {
		t.Fatalf("unexpected trace %q", out.String())
	}
}

func multiConfig() Config {
	cfg := testConfig()
	cfg.StreamURL = "" // protocol discovery must use the primary profile
	cfg.Profiles = []Profile{
		{Token: "main", Name: "Default", StreamURL: "rtsp://192.0.2.30:8554/yard",
			Width: 640, Height: 360, FPS: 8, BitrateKbps: 500, Snapshot: func() []byte { return []byte("default JPEG") }},
		{Token: "high", Name: "High <detail> & clarity", StreamURL: "rtsp://192.0.2.30:8554/yard/high",
			Width: 1920, Height: 1080, FPS: 15, BitrateKbps: 4000, Snapshot: func() []byte { return []byte("high JPEG") }},
		{Token: "low", Name: "Preview", StreamURL: "rtsp://192.0.2.30:8554/yard/low",
			Width: 320, Height: 180, FPS: 5, BitrateKbps: 200},
	}
	return cfg
}

func TestSetVideoFormat(t *testing.T) {
	cfg := multiConfig()
	h := New(cfg)
	h.SetVideoFormat("high", 3840, 2160, 24)
	h.SetVideoFormat("unknown", 1280, 720, 29)
	h.SetVideoFormat("high", 0, 720, 29)
	h.SetVideoFormat("high", 1280, -1, 29)
	h.SetVideoFormat("high", 1280, 720, 0)
	if p := cfg.Profiles[1]; p.Width != 1920 || p.Height != 1080 || p.FPS != 15 {
		t.Fatal("changed caller's profile")
	}
	for _, service := range []string{"media", "media2"} {
		path := "/onvif/" + service + "_service"
		run := func(body string) string { return call(t, h, path, body, 200) }
		for _, op := range []string{"<GetProfiles/>", "<GetVideoEncoderConfigurations/>"} {
			got := run(op)
			for _, format := range []struct{ w, h, fps int }{{640, 360, 8}, {3840, 2160, 24}, {320, 180, 5}} {
				if strings.Count(got, resolution(format.w, format.h)) != 1 ||
					strings.Count(got, fmt.Sprintf("<tt:FrameRateLimit>%d<", format.fps)) != 1 {
					t.Fatalf("%s %s: wrong profile formats: %s", service, op, got)
				}
			}
		}
		opt := run("<GetVideoEncoderConfigurationOptions><ConfigurationToken>encoder-high</ConfigurationToken></GetVideoEncoderConfigurationOptions>")
		want := "<tt:FrameRateRange><tt:Min>24</tt:Min><tt:Max>24</tt:Max>"
		if service == "media2" {
			want = `GovLengthRange="24 24" FrameRatesSupported="24"`
		}
		if !strings.Contains(opt, want) || !strings.Contains(opt, resolution(3840, 2160)) {
			t.Fatalf("%s: stale encoder options: %s", service, opt)
		}
		source := run("<GetVideoSources/>")
		if !strings.Contains(source, "<tt:Framerate>24<") || !strings.Contains(source, resolution(3840, 2160)) ||
			!strings.Contains(run("<GetVideoSourceConfigurations/>"), `width="3840" height="2160"`) {
			t.Fatalf("%s: stale source format: %s", service, source)
		}
	}
	h.SetVideoFormat("high", 512, 288, 6)
	source := call(t, h, "/onvif/media_service", "<GetVideoSources/>", 200)
	if !strings.Contains(source, "<tt:Framerate>8<") || !strings.Contains(source, resolution(640, 360)) {
		t.Fatal("source did not use the maximum dimensions and rate of the remaining profiles")
	}
}

func TestConcurrentVideoFormats(t *testing.T) {
	h := New(multiConfig())
	var group sync.WaitGroup
	for _, name := range []string{"main", "high", "low"} {
		group.Go(func() {
			for range 50 {
				h.SetVideoFormat(name, 1280, 720, 20)
				h.SetVideoFormat(name, 1920, 1080, 30)
			}
		})
	}
	for _, name := range []string{"GetProfiles", "GetVideoSources", "GetVideoEncoderConfigurationOptions"} {
		group.Go(func() {
			op := operation{XMLName: xml.Name{Local: name}}
			for i := range 100 {
				if reply, fault := h.media(op, i%2 == 0); fault != "" || reply == "" {
					t.Errorf("%s failed during update: %s", name, fault)
					return
				}
			}
		})
	}
	group.Wait()
	got := call(t, h, "/onvif/media2_service", "<GetProfiles/>", 200)
	if strings.Count(got, "<tt:FrameRateLimit>30<") != 3 || strings.Count(got, resolution(1920, 1080)) != 3 {
		t.Fatal("lost a concurrent profile update")
	}
}

func TestMultipleProfiles(t *testing.T) {
	cfg := multiConfig()
	h := New(cfg)
	cfg.Profiles[1].Token = "mutated"
	const device = "/onvif/device_service"
	services := call(t, h, device, "<GetServices><IncludeCapability>true</IncludeCapability></GetServices>", 200)
	if strings.Count(services, `MaximumNumberOfProfiles="3"`) != 2 ||
		!strings.Contains(call(t, h, device, "<GetCapabilities/>", 200), "<tt:MaximumNumberOfProfiles>3<") ||
		!strings.Contains(call(t, h, device, "<GetNetworkProtocols/>", 200), "<tt:Port>8554<") {
		t.Fatal("device did not advertise both services with three profiles on the configured listener")
	}
	for _, service := range []string{"media", "media2"} {
		t.Run(service, func(t *testing.T) {
			path := "/onvif/" + service + "_service"
			run := func(body string) string { return call(t, h, path, body, 200) }
			check := func(response string, want ...string) {
				t.Helper()
				for _, s := range want {
					if !strings.Contains(response, s) {
						t.Errorf("missing %q in %s", s, response)
					}
				}
			}
			check(run("<GetServiceCapabilities/>"), `MaximumNumberOfProfiles="3"`)
			list := run("<GetProfiles><Type>All</Type></GetProfiles>")
			check(list, `Profiles token="main"`, `Profiles token="high"`, `Profiles token="low"`,
				`High &lt;detail&gt; &amp; clarity`, `token="encoder-high"`, "<tt:UseCount>3<")
			if strings.Count(list, "Profiles token=") != 3 || strings.Index(list, `token="main"`) > strings.Index(list, `token="high"`) {
				t.Fatalf("primary profile missing or out of order: %s", list)
			}
			check(run("<GetVideoSources/>"), "<tt:Width>1920<", "<tt:Framerate>15<")
			check(run("<GetVideoSourceConfigurations/>"), `width="1920"`, "<tt:UseCount>3<")
			check(run("<GetVideoSourceConfigurationOptions/>"), `MaximumNumberOfProfiles="3"`, "<tt:VideoSourceTokensAvailable>source<")
			check(run("<GetVideoEncoderConfigurations/>"), `token="encoder"`, `token="encoder-high"`, `token="encoder-low"`)
			check(run("<GetVideoEncoderConfigurationOptions/>"), "<tt:Width>640<", "<tt:Width>1920<", "<tt:Width>320<")
			for _, op := range []string{
				"<GetVideoEncoderConfiguration><ConfigurationToken>encoder-high</ConfigurationToken></GetVideoEncoderConfiguration>",
				"<GetVideoEncoderConfigurations><ProfileToken>high</ProfileToken></GetVideoEncoderConfigurations>",
				"<GetCompatibleVideoEncoderConfigurations><ProfileToken>high</ProfileToken></GetCompatibleVideoEncoderConfigurations>",
				"<GetProfile><ProfileToken>high</ProfileToken></GetProfile>",
			} {
				r := run(op)
				check(r, `token="encoder-high"`, "<tt:Width>1920<", "<tt:BitrateLimit>4000<", "<tt:FrameRateLimit>15<")
				if strings.Contains(r, "encoder-low") || strings.Contains(r, `token="encoder"`) {
					t.Errorf("unexpected encoder in %s", r)
				}
			}
			opt := run("<GetVideoEncoderConfigurationOptions><ConfigurationToken>encoder-low</ConfigurationToken></GetVideoEncoderConfigurationOptions>")
			check(opt, "<tt:Width>320<")
			if strings.Contains(opt, "<tt:Width>640<") {
				t.Errorf("wrong options in %s", opt)
			}
			check(run("<GetStreamUri/>"), ">rtsp://192.0.2.30:8554/yard<")
			check(run("<GetStreamUri><ProfileToken>low</ProfileToken></GetStreamUri>"), ">rtsp://192.0.2.30:8554/yard/low<")
			check(run("<GetSnapshotUri><ProfileToken>high</ProfileToken></GetSnapshotUri>"), ">http://192.0.2.30:8443/snapshot.jpg?profile=high<")
			check(run("<GetSnapshotUri><ProfileToken>main</ProfileToken></GetSnapshotUri>"), ">http://192.0.2.30:8443/snapshot.jpg<")
			if service == "media2" {
				check(run("<GetVideoEncoderInstances><ConfigurationToken>source</ConfigurationToken></GetVideoEncoderInstances>"), "<tr2:Total>3<")
				filtered := run("<GetProfiles><Token>low</Token><Type>VideoEncoder</Type></GetProfiles>")
				check(filtered, `Profiles token="low"`, `token="encoder-low"`)
				if strings.Contains(filtered, "<tr2:VideoSource ") || strings.Count(filtered, "Profiles token=") != 1 {
					t.Fatalf("ignored Media2 profile selector: %s", filtered)
				}
			} else {
				check(run("<GetGuaranteedNumberOfVideoEncoderInstances><ConfigurationToken>source</ConfigurationToken></GetGuaranteedNumberOfVideoEncoderInstances>"), "<trt:H264>3<")
			}
			for _, op := range []string{
				"<GetProfiles><Token>unknown</Token></GetProfiles>",
				"<GetStreamUri><ProfileToken>../low</ProfileToken></GetStreamUri>",
				"<GetSnapshotUri><ProfileToken>main</ProfileToken><Token>high</Token></GetSnapshotUri>",
				"<GetVideoSourceConfiguration><ConfigurationToken>encoder</ConfigurationToken></GetVideoSourceConfiguration>",
				"<GetVideoEncoderConfigurationOptions><ConfigurationToken>bad</ConfigurationToken></GetVideoEncoderConfigurationOptions>",
				"<GetVideoEncoderConfigurations><ConfigurationToken>encoder-high</ConfigurationToken><ProfileToken>low</ProfileToken></GetVideoEncoderConfigurations>",
			} {
				check(call(t, h, path, op, 500), "<s:Fault>")
			}
		})
	}
}

func TestProfileSnapshots(t *testing.T) {
	h := New(multiConfig())
	h.SetVideoFormat("high", 3840, 2160, 24)
	for _, tc := range []struct {
		query string
		code  int
		want  string
	}{
		{"", 200, "default JPEG"}, {"?profile=main", 200, "default JPEG"},
		{"?profile=high", 200, "high JPEG"}, {"?profile=low", 503, ""},
		{"?profile=bogus", 404, ""}, {"?profile=", 400, ""}, {"?profile=high&profile=main", 400, ""},
	} {
		path := "/snapshot.jpg" + tc.query
		challenge := request(h, "GET", path, "", "")
		if challenge.Code != 401 {
			t.Fatalf("anonymous request to %s got %d", path, challenge.Code)
		}
		nonce := digestFields(challenge.Header().Get("WWW-Authenticate"))["nonce"]
		ha1 := md5hex("viewer:Rosetta Cam:" + h.cfg.Password)
		digest := md5hex(ha1 + ":" + nonce + ":00000001:abcdef:auth:" + md5hex("GET:"+path))
		auth := fmt.Sprintf(`Digest username="viewer", realm="Rosetta Cam", nonce="%s", uri="%s", qop=auth, nc=00000001, cnonce="abcdef", response="%s"`, nonce, path, digest)
		if request(h, "GET", path+"?changed=1", "", auth).Code != 401 {
			t.Fatal("changed URI accepted")
		}
		w := request(h, "GET", path, "", auth)
		if w.Code != tc.code || tc.want != "" && w.Body.String() != tc.want {
			t.Fatalf("snapshot %s got %d %q", path, w.Code, w.Body.String())
		}
	}
}
