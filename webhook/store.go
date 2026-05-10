package webhook

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	endpointURLSchemes = map[string]bool{"http": true, "https": true}
	eventTypeRe        = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z0-9_*]+)*$`)
	// ErrEndpointNotFound 表示按 ID 查 endpoint 时没命中。
	ErrEndpointNotFound = errors.New("endpoint not found")
	// ErrEventNotFound 表示按 ID 查 event 时没命中。
	ErrEventNotFound = errors.New("event not found")
	// ErrDeliveryNotFound 表示按 ID 查 delivery 时没命中。
	ErrDeliveryNotFound = errors.New("delivery not found")
)

// Endpoint 是一个 webhook 订阅者。
// EventTypes 为空数组表示订阅所有事件;否则按精确匹配 + 末尾 `.*` / `*` 通配符过滤。
type Endpoint struct {
	ID         string    `json:"id"`
	URL        string    `json:"url"`
	Secret     string    `json:"secret"`
	EventTypes []string  `json:"event_types"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Event 是一条入站事件,Payload 透传 JSON。
type Event struct {
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// Delivery 记录一次扇出投递的状态。一个 Event 命中 N 个 Endpoint 就产生 N 条 Delivery。
type Delivery struct {
	ID             string     `json:"id"`
	EndpointID     string     `json:"endpoint_id"`
	EventID        string     `json:"event_id"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastError      string     `json:"last_error,omitempty"`
	LastAttemptAt  *time.Time `json:"last_attempt_at,omitempty"`
	NextRetryAt    *time.Time `json:"next_retry_at,omitempty"`
	ResponseStatus int        `json:"response_status,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Delivery.Status 取值。
const (
	StatusPending = "pending"
	StatusSuccess = "success"
	StatusFailed  = "failed"
	StatusDead    = "dead"
)

// MaxAttempts 是单次投递在转 dead 之前允许尝试的总次数。
const MaxAttempts = 5

// ValidationError 让 server 层能拿到结构化错误码,避免靠 substring 匹配。
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func errInvalid(code, msg string) error {
	return &ValidationError{Code: code, Message: msg}
}

// Store 持有 endpoints / events / deliveries 三张内存表。
// 读写共用一个 sync.RWMutex;nowFn / idFn 可注入用于测试。
type Store struct {
	mu         sync.RWMutex
	endpoints  map[string]Endpoint
	events     map[string]Event
	deliveries map[string]Delivery
	nowFn      func() time.Time
	idFn       func() string
}

func NewStore() *Store {
	return &Store{
		endpoints:  map[string]Endpoint{},
		events:     map[string]Event{},
		deliveries: map[string]Delivery{},
		nowFn:      time.Now,
		idFn:       randomID,
	}
}

// SetNowFn 仅测试调用。
func (s *Store) SetNowFn(fn func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nowFn = fn
}

// SetIDFn 仅测试调用,用于让 endpoint / event / delivery 的 ID 可预测。
func (s *Store) SetIDFn(fn func() string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idFn = fn
}

// EndpointInput 是 POST /endpoints 的请求体。
// Enabled 用 *bool 区分"显式传 false"与"没传字段";没传时默认 true。
type EndpointInput struct {
	URL        string   `json:"url"`
	Secret     string   `json:"secret,omitempty"`
	EventTypes []string `json:"event_types"`
	Enabled    *bool    `json:"enabled,omitempty"`
}

// CreateEndpoint 新增订阅者。URL 必须 http/https,event_types 必须形如 `user.created` 或 `user.*`。
// Enabled 默认 true,显式传 false 才禁用;Secret 不传则自动生成。
func (s *Store) CreateEndpoint(in EndpointInput) (Endpoint, error) {
	if err := validateEndpointInput(in); err != nil {
		return Endpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn().UTC()
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	secret := in.Secret
	if secret == "" {
		secret = randomID()
	}
	ep := Endpoint{
		ID:         s.idFn(),
		URL:        in.URL,
		Secret:     secret,
		EventTypes: dedupeStrings(in.EventTypes),
		Enabled:    enabled,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	s.endpoints[ep.ID] = ep
	return ep, nil
}

// ListEndpoints 返回按 created_at 升序的全量列表。
func (s *Store) ListEndpoints() []Endpoint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Endpoint, 0, len(s.endpoints))
	for _, ep := range s.endpoints {
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// GetEndpoint 按 ID 查;不存在返 ErrEndpointNotFound。
func (s *Store) GetEndpoint(id string) (Endpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ep, ok := s.endpoints[id]
	if !ok {
		return Endpoint{}, ErrEndpointNotFound
	}
	return ep, nil
}

// EndpointPatch 表示 PATCH /endpoints/{id} 可改的字段。指针为 nil 表示不动。
type EndpointPatch struct {
	URL        *string  `json:"url,omitempty"`
	EventTypes []string `json:"event_types,omitempty"`
	Enabled    *bool    `json:"enabled,omitempty"`
}

// PatchEndpoint 局部更新;只允许改 URL / EventTypes / Enabled。Secret 不允许通过 PATCH 修改。
func (s *Store) PatchEndpoint(id string, p EndpointPatch) (Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.endpoints[id]
	if !ok {
		return Endpoint{}, ErrEndpointNotFound
	}
	if p.URL != nil {
		if err := validateURL(*p.URL); err != nil {
			return Endpoint{}, err
		}
		ep.URL = *p.URL
	}
	if p.EventTypes != nil {
		if err := validateEventTypes(p.EventTypes); err != nil {
			return Endpoint{}, err
		}
		ep.EventTypes = dedupeStrings(p.EventTypes)
	}
	if p.Enabled != nil {
		ep.Enabled = *p.Enabled
	}
	ep.UpdatedAt = s.nowFn().UTC()
	s.endpoints[id] = ep
	return ep, nil
}

// DeleteEndpoint 移除一个订阅者。返回是否真的删除了某条记录。
func (s *Store) DeleteEndpoint(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.endpoints[id]; !ok {
		return false
	}
	delete(s.endpoints, id)
	return true
}

// CreateEvent 把入站事件放进 store,不立即扇出(扇出由 Dispatcher 完成)。
func (s *Store) CreateEvent(in Event) (Event, error) {
	if err := validateEventInput(in); err != nil {
		return Event{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ev := Event{
		ID:        s.idFn(),
		Type:      in.Type,
		Payload:   normalizePayload(in.Payload),
		CreatedAt: s.nowFn().UTC(),
	}
	s.events[ev.ID] = ev
	return ev, nil
}

// ListEvents 返回事件,按 created_at 倒序。
func (s *Store) ListEvents() []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Event, 0, len(s.events))
	for _, ev := range s.events {
		out = append(out, ev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// GetEvent 按 ID 查事件。
func (s *Store) GetEvent(id string) (Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ev, ok := s.events[id]
	if !ok {
		return Event{}, ErrEventNotFound
	}
	return ev, nil
}

// MatchEndpoints 返回当前启用、且订阅了 eventType 的所有 endpoint。
// 订阅匹配规则:精确相等、末尾 `.*` 前缀通配、整个字段 `*` 全订阅。
func (s *Store) MatchEndpoints(eventType string) []Endpoint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Endpoint{}
	for _, ep := range s.endpoints {
		if !ep.Enabled {
			continue
		}
		if matchEventType(ep.EventTypes, eventType) {
			out = append(out, ep)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// matchEventType 当 patterns 为空数组时视为订阅一切。
func matchEventType(patterns []string, eventType string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if p == "*" || p == eventType {
			return true
		}
		if strings.HasSuffix(p, ".*") {
			prefix := strings.TrimSuffix(p, ".*")
			if eventType == prefix || strings.HasPrefix(eventType, prefix+".") {
				return true
			}
		}
	}
	return false
}

// CreateDelivery 在 store 里登记一条 pending 投递。
func (s *Store) CreateDelivery(endpointID, eventID string) Delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := Delivery{
		ID:         s.idFn(),
		EndpointID: endpointID,
		EventID:    eventID,
		Status:     StatusPending,
		CreatedAt:  s.nowFn().UTC(),
	}
	s.deliveries[d.ID] = d
	return d
}

// UpdateDelivery 用一个回调函数原地修改 delivery,避免外部加锁。找不到返 ErrDeliveryNotFound。
func (s *Store) UpdateDelivery(id string, fn func(*Delivery)) (Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[id]
	if !ok {
		return Delivery{}, ErrDeliveryNotFound
	}
	fn(&d)
	s.deliveries[id] = d
	return d, nil
}

// GetDelivery 查询单条投递。
func (s *Store) GetDelivery(id string) (Delivery, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.deliveries[id]
	if !ok {
		return Delivery{}, ErrDeliveryNotFound
	}
	return d, nil
}

// DeliveryFilter 用于 ListDeliveries。空值视为不过滤。
type DeliveryFilter struct {
	EndpointID string
	EventID    string
	Status     string
}

// ListDeliveries 按 created_at 倒序返回过滤后的投递记录。
func (s *Store) ListDeliveries(f DeliveryFilter) []Delivery {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Delivery, 0, len(s.deliveries))
	for _, d := range s.deliveries {
		if f.EndpointID != "" && d.EndpointID != f.EndpointID {
			continue
		}
		if f.EventID != "" && d.EventID != f.EventID {
			continue
		}
		if f.Status != "" && d.Status != f.Status {
			continue
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// validateEndpointInput 校验 URL 与 event_types。Secret 允许为空(由 store 自动生成)。
func validateEndpointInput(in EndpointInput) error {
	if err := validateURL(in.URL); err != nil {
		return err
	}
	if err := validateEventTypes(in.EventTypes); err != nil {
		return err
	}
	if in.Secret != "" && len(in.Secret) < 8 {
		return errInvalid("invalid_secret", "secret must be at least 8 chars")
	}
	return nil
}

func validateURL(raw string) error {
	if raw == "" {
		return errInvalid("invalid_url", "url is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return errInvalid("invalid_url", fmt.Sprintf("url parse failed: %s", err))
	}
	if !endpointURLSchemes[parsed.Scheme] {
		return errInvalid("invalid_url", "url must use http or https scheme")
	}
	if parsed.Host == "" {
		return errInvalid("invalid_url", "url must have a host")
	}
	return nil
}

func validateEventTypes(types []string) error {
	for _, t := range types {
		if t == "*" {
			continue
		}
		if !eventTypeRe.MatchString(t) {
			return errInvalid("invalid_event_type", fmt.Sprintf("invalid event type: %s", t))
		}
	}
	return nil
}

func validateEventInput(in Event) error {
	t := strings.TrimSpace(in.Type)
	if t == "" {
		return errInvalid("invalid_event_type", "type is required")
	}
	if !eventTypeRe.MatchString(t) {
		return errInvalid("invalid_event_type", fmt.Sprintf("invalid event type: %s", t))
	}
	if len(in.Payload) > 0 && !json.Valid(in.Payload) {
		return errInvalid("invalid_payload", "payload must be valid JSON")
	}
	return nil
}

func normalizePayload(p json.RawMessage) json.RawMessage {
	if len(p) == 0 {
		return json.RawMessage("{}")
	}
	return p
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func randomID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("id-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// DefaultStore 启动时塞两条种子:一个订阅 user.* 的 endpoint,一条已投递的 user.created 事件。
func DefaultStore() *Store {
	s := NewStore()
	enabled := true
	ep, _ := s.CreateEndpoint(EndpointInput{
		URL:        "https://example.com/webhook",
		Secret:     "demo-secret-change-me",
		EventTypes: []string{"user.*"},
		Enabled:    &enabled,
	})
	ev, _ := s.CreateEvent(Event{
		Type:    "user.created",
		Payload: json.RawMessage(`{"user_id":"u-1","email":"alice@example.com"}`),
	})
	d := s.CreateDelivery(ep.ID, ev.ID)
	now := s.nowFn().UTC()
	_, _ = s.UpdateDelivery(d.ID, func(d *Delivery) {
		d.Status = StatusSuccess
		d.Attempts = 1
		d.LastAttemptAt = &now
		d.ResponseStatus = 200
	})
	return s
}
