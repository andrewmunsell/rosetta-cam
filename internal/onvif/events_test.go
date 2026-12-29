package onvif

import (
	"context"
	"encoding/xml"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	eventsPath = "/onvif/events_service"
	subscribe  = `<CreatePullPointSubscription><InitialTerminationTime>PT1M</InitialTerminationTime></CreatePullPointSubscription>`
	pull       = `<PullMessages><Timeout>PT0S</Timeout><MessageLimit>1</MessageLimit></PullMessages>`
)

func createSub(t *testing.T, h *Handler) string {
	t.Helper()
	body := call(t, h, eventsPath, subscribe, 200)
	var env struct {
		Address string `xml:"Body>CreatePullPointSubscriptionResponse>SubscriptionReference>Address"`
	}
	if err := xml.Unmarshal([]byte(body), &env); err != nil || !strings.HasPrefix(env.Address, h.cfg.BaseURL+subscriptionPath) {
		t.Fatalf("subscription: %s (%v)", body, err)
	}
	return strings.TrimPrefix(env.Address, h.cfg.BaseURL)
}

func TestMotionSubscriptions(t *testing.T) {
	h := New(testConfig())
	first := createSub(t, h)
	expect := func(path, state, change string) {
		t.Helper()
		b := call(t, h, path, pull, 200)
		for _, want := range []string{"tns1:VideoSource/MotionAlarm", `Name="State" Value="` + state + `"`, `PropertyOperation="` + change + `"`} {
			if !strings.Contains(b, want) {
				t.Fatalf("missing %s: %s", want, b)
			}
		}
	}
	expect(first, "false", "Initialized")
	h.SetMotion(true, time.Now())
	h.SetMotion(true, time.Now())
	second := createSub(t, h)
	h.SetMotion(false, time.Now())
	expect(first, "true", "Changed")
	expect(first, "false", "Changed")
	expect(second, "true", "Initialized")
	expect(second, "false", "Changed")
	if strings.Contains(call(t, h, first, pull, 200), "NotificationMessage") {
		t.Fatal("duplicate event")
	}
	call(t, h, first, `<SetSynchronizationPoint/>`, 200)
	expect(first, "false", "Initialized")
	call(t, h, first, `<wsnt:Renew xmlns:wsnt="http://docs.oasis-open.org/wsn/b-2"><wsnt:TerminationTime>PT2M</wsnt:TerminationTime></wsnt:Renew>`, 200)
	call(t, h, first, `<Unsubscribe/>`, 200)
	call(t, h, first, pull, 500)
	call(t, h, second, pull, 200)
}

func TestLongPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New(testConfig())
		path := createSub(t, h)
		call(t, h, path, pull, 200)
		op := operation{XMLName: xml.Name{Local: "PullMessages"}, Timeout: "PT30S", MessageLimit: 20}
		poll := func(ctx context.Context) <-chan string {
			result := make(chan string, 1)
			go func() {
				body, fault := h.eventRequest(ctx, path, op)
				result <- body + fault
			}()
			synctest.Wait()
			return result
		}
		ctx, cancel := context.WithCancel(t.Context())
		result := poll(ctx)
		cancel()
		if <-result != "UnableToGetMessages" {
			t.Fatal("cancellation lost")
		}
		result = poll(t.Context())
		if <-poll(t.Context()) != "UnableToGetMessages" {
			t.Fatal("concurrent pull accepted")
		}
		h.SetMotion(true, time.Time{})
		if !strings.Contains(<-result, `Value="true"`) {
			t.Fatal("motion lost")
		}
		before := time.Now()
		result = poll(t.Context())
		if strings.Contains(<-result, "NotificationMessage") || time.Since(before) != 30*time.Second {
			t.Fatal("timeout did not return empty pull")
		}
		result = poll(t.Context())
		call(t, h, path, "<Unsubscribe/>", 200)
		if <-result != "NoSuchSubscription" {
			t.Fatal("unsubscribe failed to wake outstanding request")
		}
		path = createSub(t, h)
		call(t, h, path, pull, 200)
		call(t, h, path, "<Renew><TerminationTime>PT1S</TerminationTime></Renew>", 200)
		result = poll(t.Context())
		if <-result != "NoSuchSubscription" {
			t.Fatal("expired subscription still active")
		}
	})
}

func TestQueueAndSubscriptionBounds(t *testing.T) {
	h := New(testConfig())
	id := strings.TrimPrefix(createSub(t, h), subscriptionPath)
	for i := 0; i < maxQueue*2; i++ {
		h.SetMotion(i%2 == 0, time.Now())
	}
	if len(h.events.subs[id].queue) != maxQueue {
		t.Fatal("queue bound")
	}
	for i := 1; i < maxSubscriptions; i++ {
		createSub(t, h)
	}
	call(t, h, eventsPath, subscribe, 500)
	h.events.subs[id].expires = time.Now().Add(-time.Second)
	createSub(t, h)
}
