package webhook

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestSignDeterministic(t *testing.T) {
	body := []byte(`{"hello":"world"}`)
	got := Sign("topsecret", body)
	want := Sign("topsecret", body)
	if got != want {
		t.Fatalf("expected deterministic signature, got %s vs %s", got, want)
	}
	if got == Sign("different", body) {
		t.Fatalf("expected different secrets to yield different signatures")
	}
}

func TestBackoffFor(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, 0},
		{1, 1 * time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
		{8, 128 * time.Second},
		{10, 5 * time.Minute},
		{20, 5 * time.Minute},
	}
	for _, c := range cases {
		got := BackoffFor(c.attempts)
		if got != c.want {
			t.Errorf("BackoffFor(%d) = %v, want %v", c.attempts, got, c.want)
		}
	}
}

// fakeDeliver 是一个可控的 stub:按调用顺序返回预设的 (status, err)。
type fakeDeliver struct {
	mu     sync.Mutex
	calls  []struct{ url string; body []byte }
	plan   []struct {
		status int
		err    error
	}
	cursor int
}

func (f *fakeDeliver) push(status int, err error) {
	f.plan = append(f.plan, struct {
		status int
		err    error
	}{status, err})
}

func (f *fakeDeliver) fn() DeliverFn {
	return func(url string, body []byte, headers map[string]string) (int, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, struct{ url string; body []byte }{url, body})
		if f.cursor >= len(f.plan) {
			return 0, errors.New("no plan")
		}
		p := f.plan[f.cursor]
		f.cursor++
		return p.status, p.err
	}
}

func TestFanoutSuccessUpdatesDelivery(t *testing.T) {
	s := newTestStore(t)
	enabled := true
	ep, _ := s.CreateEndpoint(EndpointInput{
		URL:        "https://target.example/hook",
		Secret:     "secret-12345",
		EventTypes: []string{"user.*"},
		Enabled:    &enabled,
	})
	ev, _ := s.CreateEvent(Event{Type: "user.created", Payload: json.RawMessage(`{"id":1}`)})

	fk := &fakeDeliver{}
	fk.push(200, nil)
	d := NewDispatcher(s)
	d.Deliver = fk.fn()

	deliveries, err := d.Fanout(ev.ID)
	if err != nil {
		t.Fatalf("fanout failed: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 delivery, got %d", len(deliveries))
	}
	got := deliveries[0]
	if got.Status != StatusSuccess {
		t.Fatalf("expected success, got %q (last_error=%q)", got.Status, got.LastError)
	}
	if got.Attempts != 1 {
		t.Fatalf("expected attempts=1, got %d", got.Attempts)
	}
	if got.ResponseStatus != 200 {
		t.Fatalf("expected response_status=200, got %d", got.ResponseStatus)
	}
	if len(fk.calls) != 1 {
		t.Fatalf("expected 1 deliver call, got %d", len(fk.calls))
	}
	if fk.calls[0].url != ep.URL {
		t.Fatalf("expected URL %q, got %q", ep.URL, fk.calls[0].url)
	}
}

func TestFanoutFailureSchedulesRetry(t *testing.T) {
	s := newTestStore(t)
	enabled := true
	_, _ = s.CreateEndpoint(EndpointInput{
		URL:        "https://target.example/hook",
		EventTypes: []string{"order.*"},
		Enabled:    &enabled,
	})
	ev, _ := s.CreateEvent(Event{Type: "order.paid"})

	fk := &fakeDeliver{}
	fk.push(500, nil)
	d := NewDispatcher(s)
	d.Deliver = fk.fn()

	deliveries, err := d.Fanout(ev.ID)
	if err != nil {
		t.Fatalf("fanout failed: %v", err)
	}
	got := deliveries[0]
	if got.Status != StatusFailed {
		t.Fatalf("expected failed, got %q", got.Status)
	}
	if got.NextRetryAt == nil {
		t.Fatalf("expected next_retry_at to be set on failed delivery")
	}
	if got.LastError == "" {
		t.Fatalf("expected last_error to be populated")
	}
}

func TestRetryEscalatesToDeadAfterMaxAttempts(t *testing.T) {
	s := newTestStore(t)
	enabled := true
	_, _ = s.CreateEndpoint(EndpointInput{
		URL:        "https://target.example/hook",
		EventTypes: []string{"*"},
		Enabled:    &enabled,
	})
	ev, _ := s.CreateEvent(Event{Type: "billing.invoiced"})

	fk := &fakeDeliver{}
	for i := 0; i < MaxAttempts; i++ {
		fk.push(503, nil)
	}
	d := NewDispatcher(s)
	d.Deliver = fk.fn()

	deliveries, err := d.Fanout(ev.ID)
	if err != nil {
		t.Fatalf("fanout failed: %v", err)
	}
	id := deliveries[0].ID

	// 第 1 次失败已经在 Fanout 里发生;再 Retry 4 次,总共 MaxAttempts 次。
	for i := 0; i < MaxAttempts-1; i++ {
		_, err := d.Retry(id)
		if err != nil {
			t.Fatalf("retry %d failed: %v", i+2, err)
		}
	}
	final, err := s.GetDelivery(id)
	if err != nil {
		t.Fatalf("get final: %v", err)
	}
	if final.Status != StatusDead {
		t.Fatalf("expected dead after %d attempts, got %q (attempts=%d)", MaxAttempts, final.Status, final.Attempts)
	}
	if final.NextRetryAt != nil {
		t.Fatalf("expected next_retry_at to be cleared on dead, got %v", final.NextRetryAt)
	}
	// 再 Retry 一次必须被拒绝。
	if _, err := d.Retry(id); err == nil {
		t.Fatalf("expected retry on dead delivery to be rejected")
	}
}

func TestFanoutSkipsDisabledEndpoint(t *testing.T) {
	s := newTestStore(t)
	enabled := true
	disabled := false
	_, _ = s.CreateEndpoint(EndpointInput{URL: "https://a.example/x", EventTypes: []string{"*"}, Enabled: &enabled})
	_, _ = s.CreateEndpoint(EndpointInput{URL: "https://b.example/x", EventTypes: []string{"*"}, Enabled: &disabled})
	ev, _ := s.CreateEvent(Event{Type: "any.event"})

	fk := &fakeDeliver{}
	fk.push(200, nil)
	d := NewDispatcher(s)
	d.Deliver = fk.fn()

	deliveries, err := d.Fanout(ev.ID)
	if err != nil {
		t.Fatalf("fanout failed: %v", err)
	}
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 delivery (disabled endpoint skipped), got %d", len(deliveries))
	}
}
