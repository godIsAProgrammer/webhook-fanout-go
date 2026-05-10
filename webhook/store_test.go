package webhook

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s := NewStore()
	var idCounter int
	s.SetIDFn(func() string {
		idCounter++
		return idAt(idCounter)
	})
	base := time.Date(2026, 5, 9, 10, 0, 0, 0, time.UTC)
	var nowCounter int
	s.SetNowFn(func() time.Time {
		nowCounter++
		return base.Add(time.Duration(nowCounter) * time.Millisecond)
	})
	return s
}

func idAt(n int) string {
	return fmt.Sprintf("id-%d", n)
}

func TestCreateEndpointDefaultsEnabledTrue(t *testing.T) {
	s := newTestStore(t)
	ep, err := s.CreateEndpoint(EndpointInput{
		URL:        "https://example.com/hook",
		EventTypes: []string{"user.created"},
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if !ep.Enabled {
		t.Fatalf("expected default enabled=true, got %v", ep.Enabled)
	}
	if ep.Secret == "" {
		t.Fatalf("expected auto-generated secret, got empty")
	}
}

func TestCreateEndpointExplicitDisabled(t *testing.T) {
	s := newTestStore(t)
	disabled := false
	ep, err := s.CreateEndpoint(EndpointInput{
		URL:        "https://example.com/hook",
		EventTypes: []string{"*"},
		Enabled:    &disabled,
	})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if ep.Enabled {
		t.Fatalf("expected enabled=false, got true")
	}
}

func TestCreateEndpointRejectsNonHTTPScheme(t *testing.T) {
	s := newTestStore(t)
	_, err := s.CreateEndpoint(EndpointInput{
		URL:        "ftp://example.com/hook",
		EventTypes: []string{"user.created"},
	})
	if err == nil {
		t.Fatalf("expected rejection for ftp scheme")
	}
	verr, ok := err.(*ValidationError)
	if !ok || verr.Code != "invalid_url" {
		t.Fatalf("expected ValidationError invalid_url, got %v", err)
	}
}

func TestCreateEndpointRejectsBadEventType(t *testing.T) {
	s := newTestStore(t)
	_, err := s.CreateEndpoint(EndpointInput{
		URL:        "https://example.com/hook",
		EventTypes: []string{"User.Created"}, // 大写不允许
	})
	if err == nil {
		t.Fatalf("expected rejection for uppercase event type")
	}
	verr, ok := err.(*ValidationError)
	if !ok || verr.Code != "invalid_event_type" {
		t.Fatalf("expected ValidationError invalid_event_type, got %v", err)
	}
}

func TestPatchEndpoint(t *testing.T) {
	s := newTestStore(t)
	ep, _ := s.CreateEndpoint(EndpointInput{
		URL:        "https://example.com/a",
		EventTypes: []string{"user.created"},
	})
	disabled := false
	newURL := "https://example.com/b"
	patched, err := s.PatchEndpoint(ep.ID, EndpointPatch{
		URL:        &newURL,
		EventTypes: []string{"user.*", "order.paid"},
		Enabled:    &disabled,
	})
	if err != nil {
		t.Fatalf("patch failed: %v", err)
	}
	if patched.URL != newURL {
		t.Fatalf("URL not updated: %q", patched.URL)
	}
	if patched.Enabled {
		t.Fatalf("expected disabled, got enabled")
	}
	if !reflect.DeepEqual(patched.EventTypes, []string{"user.*", "order.paid"}) {
		t.Fatalf("event_types wrong: %v", patched.EventTypes)
	}
	if patched.Secret != ep.Secret {
		t.Fatalf("PATCH must not change secret; was %q now %q", ep.Secret, patched.Secret)
	}
}

func TestPatchEndpointMissing(t *testing.T) {
	s := newTestStore(t)
	_, err := s.PatchEndpoint("does-not-exist", EndpointPatch{})
	if err != ErrEndpointNotFound {
		t.Fatalf("expected ErrEndpointNotFound, got %v", err)
	}
}

func TestDeleteEndpoint(t *testing.T) {
	s := newTestStore(t)
	ep, _ := s.CreateEndpoint(EndpointInput{
		URL:        "https://example.com/x",
		EventTypes: []string{"*"},
	})
	if !s.DeleteEndpoint(ep.ID) {
		t.Fatalf("expected first delete to return true")
	}
	if s.DeleteEndpoint(ep.ID) {
		t.Fatalf("expected second delete to return false")
	}
}

func TestMatchEndpointsByEventType(t *testing.T) {
	s := newTestStore(t)
	enabled := true
	disabled := false
	a, _ := s.CreateEndpoint(EndpointInput{URL: "https://a.example/x", EventTypes: []string{"user.*"}, Enabled: &enabled})
	_, _ = s.CreateEndpoint(EndpointInput{URL: "https://b.example/x", EventTypes: []string{"order.paid"}, Enabled: &enabled})
	c, _ := s.CreateEndpoint(EndpointInput{URL: "https://c.example/x", EventTypes: []string{"*"}, Enabled: &enabled})
	_, _ = s.CreateEndpoint(EndpointInput{URL: "https://d.example/x", EventTypes: []string{"user.created"}, Enabled: &disabled})

	got := s.MatchEndpoints("user.created")
	if len(got) != 2 {
		t.Fatalf("expected 2 matches (a + c), got %d", len(got))
	}
	ids := []string{got[0].ID, got[1].ID}
	want := []string{a.ID, c.ID}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("expected %v, got %v", want, ids)
	}
}

func TestMatchEventTypeWildcardEdge(t *testing.T) {
	cases := []struct {
		patterns []string
		eventTyp string
		match    bool
	}{
		{[]string{"user.*"}, "user.created", true},
		{[]string{"user.*"}, "user.created.deleted", true},
		{[]string{"user.*"}, "user", true},
		{[]string{"user.*"}, "useradmin.created", false},
		{[]string{"user.*"}, "admin.created", false},
		{[]string{"*"}, "anything.here", true},
		{[]string{}, "anything.here", true},
		{[]string{"user.created"}, "user.created", true},
		{[]string{"user.created"}, "user.deleted", false},
	}
	for _, c := range cases {
		got := matchEventType(c.patterns, c.eventTyp)
		if got != c.match {
			t.Errorf("matchEventType(%v, %q) = %v, want %v", c.patterns, c.eventTyp, got, c.match)
		}
	}
}

func TestCreateEventValidates(t *testing.T) {
	s := newTestStore(t)
	cases := []struct {
		name    string
		in      Event
		wantErr string
	}{
		{"empty type", Event{Type: ""}, "invalid_event_type"},
		{"bad type", Event{Type: "User.Created"}, "invalid_event_type"},
		{"bad payload", Event{Type: "user.created", Payload: json.RawMessage("not json")}, "invalid_payload"},
	}
	for _, c := range cases {
		_, err := s.CreateEvent(c.in)
		if err == nil {
			t.Errorf("%s: expected error", c.name)
			continue
		}
		verr, ok := err.(*ValidationError)
		if !ok || verr.Code != c.wantErr {
			t.Errorf("%s: expected code %s, got %v", c.name, c.wantErr, err)
		}
	}
}

func TestCreateEventDefaultPayload(t *testing.T) {
	s := newTestStore(t)
	ev, err := s.CreateEvent(Event{Type: "user.created"})
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if string(ev.Payload) != "{}" {
		t.Fatalf("expected payload to default to {}, got %q", string(ev.Payload))
	}
}

func TestListDeliveriesFilter(t *testing.T) {
	s := newTestStore(t)
	d1 := s.CreateDelivery("ep-a", "ev-1")
	d2 := s.CreateDelivery("ep-a", "ev-2")
	d3 := s.CreateDelivery("ep-b", "ev-1")
	_, _ = s.UpdateDelivery(d2.ID, func(d *Delivery) { d.Status = StatusFailed })
	_, _ = s.UpdateDelivery(d3.ID, func(d *Delivery) { d.Status = StatusSuccess })

	all := s.ListDeliveries(DeliveryFilter{})
	if len(all) != 3 {
		t.Fatalf("expected 3 deliveries, got %d", len(all))
	}

	byEndpoint := s.ListDeliveries(DeliveryFilter{EndpointID: "ep-a"})
	if len(byEndpoint) != 2 {
		t.Fatalf("expected 2 deliveries for ep-a, got %d", len(byEndpoint))
	}

	byStatus := s.ListDeliveries(DeliveryFilter{Status: StatusSuccess})
	if len(byStatus) != 1 || byStatus[0].ID != d3.ID {
		t.Fatalf("expected 1 success delivery (d3), got %v", byStatus)
	}

	combined := s.ListDeliveries(DeliveryFilter{EndpointID: "ep-a", Status: StatusFailed})
	if len(combined) != 1 || combined[0].ID != d2.ID {
		t.Fatalf("expected only d2, got %v", combined)
	}
	_ = d1
}

func TestDefaultStoreSeedsOneEndpointAndOneDelivery(t *testing.T) {
	s := DefaultStore()
	endpoints := s.ListEndpoints()
	if len(endpoints) != 1 {
		t.Fatalf("expected 1 default endpoint, got %d", len(endpoints))
	}
	events := s.ListEvents()
	if len(events) != 1 {
		t.Fatalf("expected 1 default event, got %d", len(events))
	}
	deliveries := s.ListDeliveries(DeliveryFilter{})
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 default delivery, got %d", len(deliveries))
	}
	if deliveries[0].Status != StatusSuccess {
		t.Fatalf("expected seed delivery to be success, got %q", deliveries[0].Status)
	}
}
