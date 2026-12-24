package conversations

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type Handler struct {
	*Service
}

func NewHandler(service *Service) *Handler {
	if service != nil {
		service.ensureHandlers()
	}
	return &Handler{Service: service}
}

func (h *Handler) Capabilities(w http.ResponseWriter, r *http.Request) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	h.handleCapabilities(w, r)
}

func (h *Handler) Preview(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	h.handlePreview(w, r, p)
}

func (h *Handler) CreateJob(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	h.handleCreateJob(w, r, p)
}

func (h *Handler) Job(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	h.handleJob(w, r, p)
}

// ListJobs 实现 GET /api/admin/conversations/jobs，供任务页刷新后恢复。
func (h *Handler) ListJobs(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	jobs, err := h.Service.ListJobs(r.Context(), p)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "total": len(jobs)})
}

// ListAudits 实现 GET /api/admin/conversations/jobs/{id}/audit，读取该任务审计（按保留期裁剪）。
func (h *Handler) ListAudits(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	if p.AdminID == "" {
		writeError(w, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false))
		return
	}
	audits, err := h.Service.ListAudits(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	jobID := routeID(r)
	if jobID == "" {
		writeError(w, errJobNotFound())
		return
	}
	if _, err := h.Service.Job(r.Context(), p, jobID); err != nil {
		writeError(w, err)
		return
	}
	filtered := make([]AuditEvent, 0, len(audits))
	for _, ev := range audits {
		if ev.JobID == jobID {
			filtered = append(filtered, ev)
		}
	}
	if len(filtered) > 100 {
		filtered = filtered[len(filtered)-100:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"job_id": jobID, "audit": filtered})
}

func (h *Handler) Cancel(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	h.handleCancel(w, r, p)
}

func (h *Handler) Retry(w http.ResponseWriter, r *http.Request, p Principal) {
	if h == nil || h.Service == nil {
		writeError(w, errPersistence(ErrRepositoryNotReady))
		return
	}
	h.handleRetry(w, r, p)
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, newAPIError(http.StatusMethodNotAllowed, "ROBIN_METHOD_FORBIDDEN", "method not allowed", false))
}

func writeError(w http.ResponseWriter, err error) {
	apiErr := asAPIError(err)
	if apiErr == nil {
		apiErr = newAPIError(http.StatusInternalServerError, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY", "internal error", false)
	}
	if apiErr.Details == nil {
		apiErr.Details = map[string]any{}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(apiErr.Status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": apiErr})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func readStrictBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r == nil || r.Body == nil {
		return nil, newAPIError(http.StatusBadRequest, "ROBIN_PAYLOAD_NOT_JSON", "JSON body is required", false)
	}
	limited := http.MaxBytesReader(w, r.Body, limit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, newAPIError(http.StatusRequestEntityTooLarge, "ROBIN_PAYLOAD_OVERFLOW", "request body exceeds size limit", false)
		}
		return nil, newAPIError(http.StatusBadRequest, "ROBIN_PAYLOAD_NOT_JSON", "request body could not be read", false)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, newAPIError(http.StatusBadRequest, "ROBIN_PAYLOAD_NOT_JSON", "JSON body is required", false)
	}
	return raw, nil
}

func decodeJSONBytes(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return newAPIError(http.StatusBadRequest, "ROBIN_PAYLOAD_NOT_JSON", "malformed JSON payload", false)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return newAPIError(http.StatusBadRequest, "ROBIN_PAYLOAD_NOT_JSON", "trailing JSON data is not allowed", false)
	}
	return nil
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, out any, limit int64) error {
	raw, err := readStrictBody(w, r, limit)
	if err != nil {
		return err
	}
	return decodeJSONBytes(raw, out)
}

func hasUnknownField(raw []byte, name string) bool {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return false
	}
	var check func(v any) bool
	check = func(v any) bool {
		switch typed := v.(type) {
		case map[string]any:
			for key, child := range typed {
				if strings.EqualFold(key, name) {
					return true
				}
				if check(child) {
					return true
				}
			}
		case []any:
			for _, child := range typed {
				if check(child) {
					return true
				}
			}
		}
		return false
	}
	return check(value)
}

func routeID(r *http.Request) string {
	if r == nil {
		return ""
	}
	if id := r.PathValue("id"); id != "" {
		return id
	}
	path := strings.Trim(r.URL.Path, "/")
	if path == "" {
		return ""
	}
	parts := strings.Split(path, "/")
	if len(parts) >= 2 && (parts[len(parts)-1] == "cancel" || parts[len(parts)-1] == "retry") {
		return parts[len(parts)-2]
	}
	return parts[len(parts)-1]
}
