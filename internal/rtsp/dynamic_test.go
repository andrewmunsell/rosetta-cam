package rtsp

import "testing"

func TestRequestsDynamicFPS(t *testing.T) {
	const request = "videozfpsmode=dynamic&videozminfps=1"
	for _, q := range []string{request, "videozminfps=0&videozfpsmode=dynamic", request + "&camera=1"} {
		if !requestsDynamicFPS(q) {
			t.Errorf("rejected %q", q)
		}
	}
	for _, q := range []string{
		"", "videozfpsmode=dynamic", "videozminfps=1", "videozfpsmode=fixed&videozminfps=1",
		"videozfpsmode=dynamic&videozminfps=2", "videozfpsmode=dynamic&videozminfps=",
		request + "&videozminfps=1", request + "&videozfpsmode=fixed", request + "&VideoZMinFPS=2",
		request + "&videozstrength=off", request + "&videozgopmode=dynamic",
		request + "&broken=%zz", request + "&x;y", request + "&=1",
		"&" + request, request + "&", request + "&&foo=1", request + "&+videozstrength=off",
	} {
		if requestsDynamicFPS(q) {
			t.Errorf("accepted %q", q)
		}
	}
}
