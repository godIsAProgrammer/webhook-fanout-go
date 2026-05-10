package webhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"time"
)

// DeliverFn 抽象一次 HTTP POST。生产用 http.DefaultClient,测试可注入 stub。
type DeliverFn func(url string, body []byte, headers map[string]string) (status int, err error)

// Dispatcher 把 Event 扇出给匹配的 Endpoints 并写入 Delivery 记录。
// DeliverFn 默认走 http.DefaultClient.Post;Timeout 仅作用于默认 client。
type Dispatcher struct {
	Store     *Store
	Deliver   DeliverFn
	Timeout   time.Duration
	UserAgent string
}

func NewDispatcher(store *Store) *Dispatcher {
	return &Dispatcher{
		Store:     store,
		Timeout:   5 * time.Second,
		UserAgent: "webhook-fanout-go/1.0",
	}
}

// Sign 计算 X-Webhook-Signature 头的值,格式 `sha256=<hex>`。
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Fanout 把单个事件投递给所有匹配的 endpoint,返回 delivery id 列表。
// 每个 delivery 独立尝试,任一失败不影响其他。
func (d *Dispatcher) Fanout(eventID string) ([]Delivery, error) {
	ev, err := d.Store.GetEvent(eventID)
	if err != nil {
		return nil, err
	}
	endpoints := d.Store.MatchEndpoints(ev.Type)
	out := make([]Delivery, 0, len(endpoints))
	for _, ep := range endpoints {
		del := d.Store.CreateDelivery(ep.ID, ev.ID)
		updated, _ := d.attempt(del.ID, ep, ev)
		out = append(out, updated)
	}
	return out, nil
}

// Retry 重投单条已存在的 delivery。dead 状态拒绝重试,其它状态(failed/success/pending)允许。
func (d *Dispatcher) Retry(deliveryID string) (Delivery, error) {
	del, err := d.Store.GetDelivery(deliveryID)
	if err != nil {
		return Delivery{}, err
	}
	if del.Status == StatusDead {
		return del, errInvalid("delivery_dead", "delivery is dead, cannot retry")
	}
	ep, err := d.Store.GetEndpoint(del.EndpointID)
	if err != nil {
		return Delivery{}, err
	}
	ev, err := d.Store.GetEvent(del.EventID)
	if err != nil {
		return Delivery{}, err
	}
	updated, err := d.attempt(deliveryID, ep, ev)
	return updated, err
}

// attempt 执行一次投递并按结果改 delivery 状态。
// 成功 → success;失败但 attempts < MaxAttempts → failed + next_retry_at;
// 失败且 attempts >= MaxAttempts → dead。
func (d *Dispatcher) attempt(deliveryID string, ep Endpoint, ev Event) (Delivery, error) {
	body, err := buildBody(ev)
	if err != nil {
		return Delivery{}, err
	}
	headers := map[string]string{
		"Content-Type":         "application/json",
		"User-Agent":           d.UserAgent,
		"X-Webhook-Signature":  Sign(ep.Secret, body),
		"X-Webhook-Event-Id":   ev.ID,
		"X-Webhook-Event-Type": ev.Type,
	}
	deliverFn := d.Deliver
	if deliverFn == nil {
		deliverFn = httpDeliver(d.Timeout)
	}
	status, deliverErr := deliverFn(ep.URL, body, headers)
	now := d.Store.nowFn().UTC()
	updated, err := d.Store.UpdateDelivery(deliveryID, func(del *Delivery) {
		del.Attempts++
		del.LastAttemptAt = &now
		del.ResponseStatus = status
		switch {
		case deliverErr == nil && status >= 200 && status < 300:
			del.Status = StatusSuccess
			del.LastError = ""
			del.NextRetryAt = nil
		case del.Attempts >= MaxAttempts:
			del.Status = StatusDead
			del.NextRetryAt = nil
			if deliverErr != nil {
				del.LastError = deliverErr.Error()
			} else {
				del.LastError = fmt.Sprintf("non-2xx response: %d", status)
			}
		default:
			del.Status = StatusFailed
			next := now.Add(BackoffFor(del.Attempts))
			del.NextRetryAt = &next
			if deliverErr != nil {
				del.LastError = deliverErr.Error()
			} else {
				del.LastError = fmt.Sprintf("non-2xx response: %d", status)
			}
		}
	})
	return updated, err
}

// BackoffFor 返回第 attempts 次失败后到下次重试的等待时长。指数退避:2^(attempts-1) 秒,封顶 5 分钟。
func BackoffFor(attempts int) time.Duration {
	if attempts <= 0 {
		return 0
	}
	d := time.Duration(1) << (attempts - 1) // 1,2,4,8,16,...
	max := 5 * time.Minute
	out := d * time.Second
	if out > max {
		return max
	}
	return out
}

// buildBody 把 Event 序列化成发往订阅端的 JSON body。
// 形如 {"event_id":"...","type":"...","payload":..., "created_at":"..."}。
func buildBody(ev Event) ([]byte, error) {
	wrap := struct {
		EventID   string          `json:"event_id"`
		Type      string          `json:"type"`
		Payload   json.RawMessage `json:"payload"`
		CreatedAt time.Time       `json:"created_at"`
	}{
		EventID:   ev.ID,
		Type:      ev.Type,
		Payload:   ev.Payload,
		CreatedAt: ev.CreatedAt,
	}
	return json.Marshal(wrap)
}

// httpDeliver 用标准库 http.Client 真实 POST。
func httpDeliver(timeout time.Duration) DeliverFn {
	client := &http.Client{Timeout: timeout}
	return func(url string, body []byte, headers map[string]string) (int, error) {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		// 排序写 header 让请求可重放(测试断言更稳)。
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			req.Header.Set(k, headers[k])
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}
}

// FormatDuration 给 metrics / response 用,统一秒数表示。
func FormatDuration(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}
