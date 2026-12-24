package conversations

import (
	"net/http"
)

type cachedInvokeFunc func(service *Service, w http.ResponseWriter, r *http.Request, p Principal)

var cachedHandlers = map[string]cachedInvokeFunc{}
var cachedAdminHandler cachedInvokeFunc

func registerCachedHandler(name string, fn cachedInvokeFunc) {
	cachedHandlers[name] = fn
}

func registerCachedAdminHandler(fn cachedInvokeFunc) {
	cachedAdminHandler = fn
}

func (s *Service) ensureHandlers() {
	if len(cachedHandlers) > 0 {
		return
	}
	registerCachedHandler("capabilities", func(s *Service, w http.ResponseWriter, r *http.Request, p Principal) {
		s.handleCapabilities(w, r)
	})
	registerCachedHandler("preview", func(s *Service, w http.ResponseWriter, r *http.Request, p Principal) {
		s.handlePreview(w, r, p)
	})
	registerCachedHandler("createJob", func(s *Service, w http.ResponseWriter, r *http.Request, p Principal) {
		s.handleCreateJob(w, r, p)
	})
	registerCachedHandler("job", func(s *Service, w http.ResponseWriter, r *http.Request, p Principal) {
		s.handleJob(w, r, p)
	})
	registerCachedHandler("cancel", func(s *Service, w http.ResponseWriter, r *http.Request, p Principal) {
		s.handleCancel(w, r, p)
	})
	registerCachedHandler("retry", func(s *Service, w http.ResponseWriter, r *http.Request, p Principal) {
		s.handleRetry(w, r, p)
	})
}

func (s *Service) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	report, err := s.Capabilities(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Service) handlePreview(w http.ResponseWriter, r *http.Request, p Principal) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	var req PreviewRequest
	if err := decodeStrictJSON(w, r, &req, 64*1024); err != nil {
		writeError(w, err)
		return
	}
	preview, err := s.Preview(r.Context(), p, req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Service) handleCreateJob(w http.ResponseWriter, r *http.Request, p Principal) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	var req CreateJobRequest
	raw, err := readStrictBody(w, r, 64*1024)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := decodeJSONBytes(raw, &req); err != nil {
		writeError(w, err)
		return
	}
	if hasUnknownField(raw, "conversation_ids") {
		writeError(w, errParam("client-specified conversation_ids are forbidden"))
		return
	}
	if req.Confirm.Mode == ModeAll {
		writeError(w, errAllUnavailable())
		return
	}
	job, err := s.CreateJob(r.Context(), p, req, r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Service) handleJob(w http.ResponseWriter, r *http.Request, p Principal) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	id := routeID(r)
	job, err := s.Job(r.Context(), p, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Service) handleCancel(w http.ResponseWriter, r *http.Request, p Principal) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	job, err := s.Cancel(r.Context(), p, routeID(r))
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusOK
	if job.Transitioned {
		status = http.StatusAccepted
	}
	writeJSON(w, status, job)
}

func (s *Service) handleRetry(w http.ResponseWriter, r *http.Request, p Principal) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	preview, err := s.Retry(r.Context(), p, routeID(r))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, preview)
}
