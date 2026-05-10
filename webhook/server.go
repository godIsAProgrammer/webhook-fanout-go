package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Server 把 Store 与 Dispatcher 串成 HTTP API。
type Server struct {
	Store      *Store
	Dispatcher *Dispatcher
}

func NewServer(store *Store) *Server {
	if store == nil {
		store = DefaultStore()
	}
	return &Server{
		Store:      store,
		Dispatcher: NewDispatcher(store),
	}
}

// Handler 把所有路由挂到一个 http.ServeMux 上。
// /endpoints 处理列表 + 创建,/endpoints/ 处理单条 GET / PATCH / DELETE。
// /events 处理列表 + 创建,/events/ 处理单条查询。
// /deliveries 处理列表(支持过滤),/deliveries/ 处理单条 + retry。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/endpoints", s.handleEndpoints)
	mux.HandleFunc("/endpoints/", s.handleEndpointItem)
	mux.HandleFunc("/events", s.handleEvents)
	mux.HandleFunc("/events/", s.handleEventItem)
	mux.HandleFunc("/deliveries", s.handleDeliveries)
	mux.HandleFunc("/deliveries/", s.handleDeliveryItem)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleEndpoints(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"endpoints": s.Store.ListEndpoints()})
	case http.MethodPost:
		var in EndpointInput
		if err := decodeJSON(r, &in); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		ep, err := s.Store.CreateEndpoint(in)
		if err != nil {
			handleStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"endpoint": ep})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func (s *Server) handleEndpointItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/endpoints/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		ep, err := s.Store.GetEndpoint(id)
		if err != nil {
			handleStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"endpoint": ep})
	case http.MethodPatch:
		var p EndpointPatch
		if err := decodeJSON(r, &p); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		ep, err := s.Store.PatchEndpoint(id, p)
		if err != nil {
			handleStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"endpoint": ep})
	case http.MethodDelete:
		if !s.Store.DeleteEndpoint(id) {
			writeError(w, http.StatusNotFound, "endpoint_not_found", "endpoint not found")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"events": s.Store.ListEvents()})
	case http.MethodPost:
		var in Event
		if err := decodeJSON(r, &in); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		ev, err := s.Store.CreateEvent(in)
		if err != nil {
			handleStoreError(w, err)
			return
		}
		deliveries, err := s.Dispatcher.Fanout(ev.ID)
		if err != nil {
			handleStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"event":      ev,
			"deliveries": deliveries,
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}

func (s *Server) handleEventItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/events/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ev, err := s.Store.GetEvent(id)
	if err != nil {
		handleStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"event": ev})
}

func (s *Server) handleDeliveries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	q := r.URL.Query()
	filter := DeliveryFilter{
		EndpointID: q.Get("endpoint_id"),
		EventID:    q.Get("event_id"),
		Status:     q.Get("status"),
	}
	if filter.Status != "" && !validStatus(filter.Status) {
		writeError(w, http.StatusBadRequest, "invalid_status", "status must be pending/success/failed/dead")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deliveries": s.Store.ListDeliveries(filter)})
}

func (s *Server) handleDeliveryItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/deliveries/")
	parts := strings.SplitN(rest, "/", 2)
	id := parts[0]
	if id == "" {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if len(parts) == 2 {
		if parts[1] == "retry" {
			s.handleDeliveryRetry(w, r, id)
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	del, err := s.Store.GetDelivery(id)
	if err != nil {
		handleStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"delivery": del})
}

func (s *Server) handleDeliveryRetry(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	del, err := s.Dispatcher.Retry(id)
	if err != nil {
		handleStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"delivery": del})
}

func validStatus(s string) bool {
	switch s {
	case StatusPending, StatusSuccess, StatusFailed, StatusDead:
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "code": code})
}

func decodeJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return fmt.Errorf("body is empty")
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func handleStoreError(w http.ResponseWriter, err error) {
	var verr *ValidationError
	if errors.As(err, &verr) {
		writeError(w, http.StatusBadRequest, verr.Code, verr.Message)
		return
	}
	switch {
	case errors.Is(err, ErrEndpointNotFound):
		writeError(w, http.StatusNotFound, "endpoint_not_found", err.Error())
	case errors.Is(err, ErrEventNotFound):
		writeError(w, http.StatusNotFound, "event_not_found", err.Error())
	case errors.Is(err, ErrDeliveryNotFound):
		writeError(w, http.StatusNotFound, "delivery_not_found", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}
