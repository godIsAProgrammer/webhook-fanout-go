package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	s := newTestStore(t)
	srv := &Server{Store: s, Dispatcher: NewDispatcher(s)}
	// 默认所有投递成功,避免测试时跑真实网络。
	srv.Dispatcher.Deliver = func(url string, body []byte, headers map[string]string) (int, error) {
		return 200, nil
	}
	return srv
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(buf)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

func TestHealthEndpoint(t *testing.T) {
	srv := newTestServer(t)
	status, body := doJSON(t, srv.Handler(), "GET", "/health", nil)
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if body["ok"] != true {
		t.Fatalf("expected ok=true, got %v", body)
	}
}

func TestCreateEndpointAndList(t *testing.T) {
	srv := newTestServer(t)
	status, body := doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://target.example/hook",
		"event_types": []string{"user.created", "user.updated"},
	})
	if status != 201 {
		t.Fatalf("expected 201, got %d (body=%v)", status, body)
	}
	ep := body["endpoint"].(map[string]any)
	if ep["url"] != "https://target.example/hook" {
		t.Fatalf("url mismatch: %v", ep["url"])
	}

	status, body = doJSON(t, srv.Handler(), "GET", "/endpoints", nil)
	if status != 200 {
		t.Fatalf("list expected 200, got %d", status)
	}
	endpoints := body["endpoints"].([]any)
	if len(endpoints) != 1 {
		t.Fatalf("expected 1 endpoint, got %d", len(endpoints))
	}
}

func TestCreateEndpointRejectsBadURL(t *testing.T) {
	srv := newTestServer(t)
	status, body := doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "javascript:alert(1)",
		"event_types": []string{"user.created"},
	})
	if status != 400 {
		t.Fatalf("expected 400, got %d", status)
	}
	if body["code"] != "invalid_url" {
		t.Fatalf("expected code invalid_url, got %v", body["code"])
	}
}

func TestPatchEndpointHTTP(t *testing.T) {
	srv := newTestServer(t)
	_, body := doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://target.example/hook",
		"event_types": []string{"user.created"},
	})
	id := body["endpoint"].(map[string]any)["id"].(string)

	status, body := doJSON(t, srv.Handler(), "PATCH", "/endpoints/"+id, map[string]any{
		"enabled": false,
	})
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if body["endpoint"].(map[string]any)["enabled"] != false {
		t.Fatalf("expected enabled=false, got %v", body["endpoint"])
	}
}

func TestDeleteEndpointHTTP(t *testing.T) {
	srv := newTestServer(t)
	_, body := doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://target.example/hook",
		"event_types": []string{"*"},
	})
	id := body["endpoint"].(map[string]any)["id"].(string)

	req := httptest.NewRequest("DELETE", "/endpoints/"+id, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 204 {
		t.Fatalf("expected 204, got %d", rec.Code)
	}

	// 再删一次应该 404。
	req = httptest.NewRequest("DELETE", "/endpoints/"+id, nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected 404 on second delete, got %d", rec.Code)
	}
}

func TestPostEventFansOutAndReturnsDeliveries(t *testing.T) {
	srv := newTestServer(t)
	_, _ = doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://a.example/hook",
		"event_types": []string{"order.*"},
	})
	_, _ = doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://b.example/hook",
		"event_types": []string{"user.created"},
	})

	status, body := doJSON(t, srv.Handler(), "POST", "/events", map[string]any{
		"type":    "order.paid",
		"payload": map[string]any{"order_id": "o-1"},
	})
	if status != 201 {
		t.Fatalf("expected 201, got %d (body=%v)", status, body)
	}
	deliveries := body["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 delivery (only a.example matches order.*), got %d", len(deliveries))
	}
	d := deliveries[0].(map[string]any)
	if d["status"] != StatusSuccess {
		t.Fatalf("expected success, got %q", d["status"])
	}
}

func TestListDeliveriesFilterByStatus(t *testing.T) {
	srv := newTestServer(t)
	// 注入一个总返回 503 的 client,让 fanout 落 failed。
	srv.Dispatcher.Deliver = func(url string, body []byte, headers map[string]string) (int, error) {
		return 503, nil
	}
	_, _ = doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://target.example/hook",
		"event_types": []string{"*"},
	})
	_, _ = doJSON(t, srv.Handler(), "POST", "/events", map[string]any{
		"type": "user.created",
	})

	status, body := doJSON(t, srv.Handler(), "GET", "/deliveries?status=failed", nil)
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	deliveries := body["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 failed delivery, got %d", len(deliveries))
	}

	// 非法 status 必须 400 + invalid_status。
	status, body = doJSON(t, srv.Handler(), "GET", "/deliveries?status=lol", nil)
	if status != 400 || body["code"] != "invalid_status" {
		t.Fatalf("expected 400 invalid_status, got %d %v", status, body)
	}
}

func TestRetryEndpoint(t *testing.T) {
	srv := newTestServer(t)
	calls := 0
	srv.Dispatcher.Deliver = func(url string, body []byte, headers map[string]string) (int, error) {
		calls++
		if calls == 1 {
			return 503, nil
		}
		return 200, nil
	}
	_, _ = doJSON(t, srv.Handler(), "POST", "/endpoints", map[string]any{
		"url":         "https://target.example/hook",
		"event_types": []string{"*"},
	})
	_, body := doJSON(t, srv.Handler(), "POST", "/events", map[string]any{
		"type": "user.created",
	})
	deliveries := body["deliveries"].([]any)
	id := deliveries[0].(map[string]any)["id"].(string)

	status, body := doJSON(t, srv.Handler(), "POST", "/deliveries/"+id+"/retry", nil)
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	d := body["delivery"].(map[string]any)
	if d["status"] != StatusSuccess {
		t.Fatalf("expected success after retry, got %q", d["status"])
	}
	if int(d["attempts"].(float64)) != 2 {
		t.Fatalf("expected attempts=2, got %v", d["attempts"])
	}
}

func TestUnknownPathReturns404WithCode(t *testing.T) {
	srv := newTestServer(t)
	req := httptest.NewRequest("GET", "/nonsense", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	body := strings.TrimSpace(rec.Body.String())
	if body != "404 page not found" {
		// http.ServeMux 自带的 404 行为;此处仅记录,允许变化。
		t.Logf("note: ServeMux default 404 body = %q", body)
	}
}
