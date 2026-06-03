// Package api wires the HTTP routes for /v1/responses to a proxy.Proxy.
package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/go-logr/logr"
	"github.com/llm-d/llm-d-responses/pkg/common"
	"github.com/llm-d/llm-d-responses/pkg/proxy"
)

// Server holds the routing state. It is a plain http.Handler so it can be
// embedded in any net/http server.
type Server struct {
	proxy  *proxy.Proxy
	logger logr.Logger
}

// NewServer constructs a Server.
func NewServer(p *proxy.Proxy, logger logr.Logger) *Server {
	return &Server{proxy: p, logger: logger}
}

// Handler returns an http.Handler that dispatches /v1/responses requests.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/responses", s.handleResponsesCollection)
	mux.HandleFunc("/v1/responses/", s.handleResponseItem)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	return s.recover(s.requestLog(mux))
}

func (s *Server) handleResponsesCollection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	var req common.CreateRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.proxy.HandleCreate(r.Context(), w, &req); err != nil {
		s.logger.Error(err, "Failed to handle POST /v1/responses")
		// Headers may already be sent on streaming path; only write 500 if not.
		// http.ResponseWriter offers no public "headers sent" check, so we trust
		// the proxy to have written something. As a fallback, attempt the error
		// write and ignore the duplicate-header warning.
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func (s *Server) handleResponseItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/responses/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		// MAYAB - check if get for a specific response returns only the last llm response
		// like:
		// 		{
		//   "id": "1111",
		//   "object": "response",
		//   "status": "completed",
		//   "model": "gpt-4.5-preview",
		//   "output": [
		//     {
		//       "type": "message",
		//       "role": "assistant",
		//       "content": [
		//         {
		//           "type": "output_text",
		//           "text": "a1"
		//         }
		//       ]
		//     }
		//   ],
		//   "usage": {
		//     "input_tokens": 15,
		//     "output_tokens": 20,
		//     "total_tokens": 35
		//   }
		// }
		if err := s.proxy.HandleGet(r.Context(), w, id); err != nil {
			s.logger.Error(err, "Failed to handle GET /v1/responses/<id>", "id", id)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	case http.MethodDelete:
		// MAYAB make sure that is behaves OK
		if err := s.proxy.HandleDelete(r.Context(), w, id); err != nil {
			s.logger.Error(err, "Failed to handle DELETE /v1/responses/<id>", "id", id)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	default:
		w.Header().Set("Allow", "GET, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// requestLog logs method/path/status for each request.
func (s *Server) requestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		s.logger.Info("Request completed", "method", r.Method, "path", r.URL.Path, "status", sw.status)
	})
}

// recover catches panics in handlers so a single bad request can't crash the server.
func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error(nil, "Failed to serve %s %s: panic: %v", r.Method, r.URL.Path, rec)
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.wrote {
		s.status = code
		s.wrote = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

// Flush forwards to the underlying writer if it supports flushing (SSE path).
func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
