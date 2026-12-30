package onvif

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxSubscriptions = 16
	maxQueue         = 64
	defaultLease     = time.Minute
	eventCaps        = `<tev:Capabilities WSSubscriptionPolicySupport="false" WSPullPointSupport="true" WSPausableSubscriptionManagerInterfaceSupport="false" MaxPullPoints="16" PersistentNotificationStorage="false"/>`
	topicDialect     = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
	simpleDialect    = "http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete"
	topicSet         = `<tev:TopicNamespaceLocation>http://www.onvif.org/onvif/ver10/topics/topicns.xml</tev:TopicNamespaceLocation>
<wsnt:FixedTopicSet>true</wsnt:FixedTopicSet>
<wstop:TopicSet><tns1:VideoSource><MotionAlarm wstop:topic="true">
<tt:MessageDescription IsProperty="true">
 <tt:Source><tt:SimpleItemDescription Name="Source" Type="tt:ReferenceToken"/></tt:Source>
 <tt:Data><tt:SimpleItemDescription Name="State" Type="xsd:boolean"/></tt:Data>
</tt:MessageDescription>
</MotionAlarm></tns1:VideoSource></wstop:TopicSet>
<wsnt:TopicExpressionDialect>` + simpleDialect + `</wsnt:TopicExpressionDialect>
<wsnt:TopicExpressionDialect>` + topicDialect + `</wsnt:TopicExpressionDialect>
<tev:MessageContentFilterDialect>http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter</tev:MessageContentFilterDialect>
<tev:MessageContentSchemaLocation>http://www.onvif.org/onvif/ver10/schema/onvif.xsd</tev:MessageContentSchemaLocation>`
)

type motion struct {
	active, initial bool
	at              time.Time
}
type subscription struct {
	expires time.Time
	queue   []motion
	ready   chan struct{}
	pulling bool
}

func (s *subscription) notify() {
	select {
	case s.ready <- struct{}{}:
	default:
	}
}

func (s *subscription) enqueue(m motion) {
	if len(s.queue) >= maxQueue {
		s.queue = s.queue[1:]
	}
	s.queue = append(s.queue, m)
	s.notify()
}

type eventState struct {
	mu     sync.Mutex
	active bool
	subs   map[string]*subscription
}

// SetMotion broadcasts edges without blocking on network I/O. Each subscriber
// also receives an initial state, even when created in the middle of an alarm.
func (h *Handler) SetMotion(active bool, at time.Time) {
	e := &h.events
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active == active {
		return
	}
	e.active = active
	now := time.Now()
	if at.IsZero() {
		at = now
	}
	for _, s := range e.subs {
		if now.Before(s.expires) {
			s.enqueue(motion{active: active, at: at})
		}
	}
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// ONVIF clients normally use PT60S, PT1M or an absolute UTC expiry.
var durationRE = regexp.MustCompile(`^PT([0-9]+H)?([0-9]+M)?([0-9]+(\.[0-9]+)?S)?$`)

func duration(v string) (time.Duration, bool) {
	if !durationRE.MatchString(v) {
		return 0, false
	}
	d, err := time.ParseDuration(strings.ToLower(v[2:]))
	return d, err == nil
}

func expiry(now time.Time, value string) (time.Time, bool) {
	d := defaultLease
	if value != "" {
		var ok bool
		d, ok = duration(value)
		if !ok {
			t, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				return time.Time{}, false
			}
			d = t.Sub(now)
		}
	}
	return now.Add(min(d, time.Hour)), d > 0
}

func (h *Handler) eventRequest(ctx context.Context, path string, op operation) (string, string) {
	e := &h.events
	name := op.XMLName.Local
	switch name {
	case "GetServiceCapabilities":
		return wrap("tev", name, eventCaps), ""
	case "GetEventProperties":
		return wrap("tev", name, topicSet), ""
	case "CreatePullPointSubscription":
		e.mu.Lock()
		defer e.mu.Unlock()
		now := time.Now()
		end, ok := expiry(now, op.InitialTerminationTime)
		if !ok {
			return "", "InvalidArgVal"
		}
		for id, sub := range e.subs {
			if !now.Before(sub.expires) {
				delete(e.subs, id)
				sub.notify()
			}
		}
		if len(e.subs) >= maxSubscriptions {
			return "", "MaxPullPointsReached"
		}
		id := randomID()
		sub := &subscription{expires: end, ready: make(chan struct{}, 1)}
		sub.enqueue(motion{active: e.active, initial: true, at: now})
		e.subs[id] = sub
		return wrap("tev", name, fmt.Sprintf(`<tev:SubscriptionReference><wsa:Address>%s</wsa:Address></tev:SubscriptionReference><wsnt:CurrentTime>%s</wsnt:CurrentTime><wsnt:TerminationTime>%s</wsnt:TerminationTime>`, escape(h.cfg.BaseURL+subscriptionPath+id), stamp(now), stamp(end))), ""
	}
	id, ok := strings.CutPrefix(path, subscriptionPath)
	if !ok {
		return "", "ActionNotSupported"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	sub := e.subs[id]
	if sub == nil || !now.Before(sub.expires) {
		delete(e.subs, id)
		return "", "NoSuchSubscription"
	}
	switch name {
	case "Unsubscribe":
		delete(e.subs, id)
		sub.notify()
		return wrap("wsnt", name, ""), ""
	case "Renew":
		end, ok := expiry(now, op.TerminationTime)
		if !ok {
			return "", "InvalidArgVal"
		}
		sub.expires = end
		sub.notify()
		return wrap("wsnt", name, fmt.Sprintf(`<wsnt:TerminationTime>%s</wsnt:TerminationTime><wsnt:CurrentTime>%s</wsnt:CurrentTime>`, stamp(end), stamp(now))), ""
	case "SetSynchronizationPoint":
		sub.enqueue(motion{active: e.active, initial: true, at: now})
		return wrap("tev", name, ""), ""
	case "PullMessages":
		timeout, ok := duration(op.Timeout)
		if !ok || op.MessageLimit <= 0 {
			return "", "InvalidArgVal"
		}
		if sub.pulling {
			return "", "UnableToGetMessages"
		}
		sub.pulling = true
		defer func() { sub.pulling = false }()
		deadline := now.Add(min(timeout, time.Minute))
		// Always recheck the queue and lease after a wakeup. Renew and Unsubscribe
		// can arrive over a second HTTP connection during an outstanding long poll.
		for len(sub.queue) == 0 && now.Before(deadline) {
			delay := min(deadline.Sub(now), sub.expires.Sub(now))
			e.mu.Unlock()
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
			case <-sub.ready:
			case <-timer.C:
			}
			timer.Stop()
			e.mu.Lock()
			if ctx.Err() != nil {
				return "", "UnableToGetMessages"
			}
			now = time.Now()
			if e.subs[id] != sub || !now.Before(sub.expires) {
				return "", "NoSuchSubscription"
			}
		}
		var b strings.Builder
		fmt.Fprintf(&b, `<tev:CurrentTime>%s</tev:CurrentTime><tev:TerminationTime>%s</tev:TerminationTime>`, stamp(now), stamp(sub.expires))
		count := min(op.MessageLimit, len(sub.queue))
		for _, event := range sub.queue[:count] {
			change := "Changed"
			if event.initial {
				change = "Initialized"
			}
			fmt.Fprintf(&b, `<wsnt:NotificationMessage><wsnt:Topic Dialect="%s">tns1:VideoSource/MotionAlarm</wsnt:Topic>
<wsnt:Message><tt:Message UtcTime="%s" PropertyOperation="%s">
 <tt:Source><tt:SimpleItem Name="Source" Value="source"/></tt:Source>
 <tt:Data><tt:SimpleItem Name="State" Value="%t"/></tt:Data>
</tt:Message></wsnt:Message></wsnt:NotificationMessage>`, simpleDialect, stamp(event.at), change, event.active)
		}
		sub.queue = sub.queue[count:]
		return wrap("tev", name, b.String()), ""
	default:
		return "", "ActionNotSupported"
	}
}
