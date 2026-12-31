package live

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var allowedStaticExts = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "application/javascript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".svg":  "image/svg+xml",
	".ico":  "image/x-icon",
	".json": "application/json; charset=utf-8",
}

// Server wires the static demo-site assets, live disk bundle endpoints,
// /api/pulse telemetry, and whitelisted serialized write actions.
// Deliberately emits NO CORS headers (same-origin loopback / tailscale serve only).
type Server struct {
	cfg       Config
	runner    *ActionRunner
	collector *PulseCollector
}

func NewServer(cfg Config, nowFn func() time.Time) (*Server, error) {
	if err := cfg.ResolveAndValidate(); err != nil {
		return nil, err
	}
	runner := NewActionRunner(cfg, nowFn)
	collector := NewPulseCollector(cfg, runner, nowFn)
	return &Server{
		cfg:       cfg,
		runner:    runner,
		collector: collector,
	}, nil
}

func (s *Server) Config() Config {
	return s.cfg
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")

	rawPath := r.URL.Path
	if hasPathTraversalSegment(rawPath) || hasPathTraversalSegment(r.URL.RawPath) {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}

	switch rawPath {
	// Whitelisted write actions (POST only; fixed argv; serialized under single mutex).
	case "/api/actions/rerun":
		s.handleTriggerAction(w, r, ActionRerun)
		return
	case "/api/actions/controller-stop":
		s.handleTriggerAction(w, r, ActionControllerStop)
		return
	case "/api/actions/controller-start":
		s.handleTriggerAction(w, r, ActionControllerStart)
		return

	// Read-only action status & cluster pulse endpoints.
	case "/api/actions/status":
		if !allowReadOnlyMethod(w, r) {
			return
		}
		writeNoStoreJSON(w, http.StatusOK, s.runner.Status())
		return
	case "/api/pulse":
		if !allowReadOnlyMethod(w, r) {
			return
		}
		pulse := s.collector.Collect(r.Context())
		writeNoStoreJSON(w, http.StatusOK, pulse)
		return

	// Live bundle endpoints read directly from disk on every request so atomic
	// rerun promotion is visible immediately on reload without restarting wrapper.
	case "/data/evidence-bundle.json":
		if !allowReadOnlyMethod(w, r) {
			return
		}
		serveDiskBundle(w, r, s.cfg.BundlePath)
		return
	case "/data/baseline-bundle.json":
		if !allowReadOnlyMethod(w, r) {
			return
		}
		serveDiskBundle(w, r, s.cfg.BaselinePath)
		return
	}

	// Any non-whitelisted /api/* or /data/* path returns 404 regardless of method.
	if strings.HasPrefix(rawPath, "/api/") || rawPath == "/api" || strings.HasPrefix(rawPath, "/data/") || rawPath == "/data" {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}

	s.serveStaticSiteFile(w, r, rawPath)
}

func (s *Server) handleTriggerAction(w http.ResponseWriter, r *http.Request, action string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeNoStoreJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error":   "method not allowed; write actions require POST",
			"allowed": http.MethodPost,
		})
		return
	}
	// Drain and discard any body (write actions accept zero caller parameters).
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4096))

	status, err := s.runner.Trigger(action)
	if err != nil {
		if errors.Is(err, ErrActionBusy) {
			writeNoStoreJSON(w, http.StatusConflict, map[string]any{
				"error":  err.Error(),
				"busy":   true,
				"status": status,
			})
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeNoStoreJSON(w, http.StatusAccepted, status)
}

func serveDiskBundle(w http.ResponseWriter, r *http.Request, filePath string) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeErrorJSON(w, http.StatusNotFound, "bundle file not found")
			return
		}
		writeErrorJSON(w, http.StatusInternalServerError, "failed to read bundle file")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

func (s *Server) serveStaticSiteFile(w http.ResponseWriter, r *http.Request, rawPath string) {
	rel := strings.TrimPrefix(rawPath, "/")
	if rel == "" {
		rel = "index.html"
	}
	if strings.ContainsRune(rel, 0) || strings.ContainsRune(rel, '\\') {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}

	ext := strings.ToLower(filepath.Ext(rel))
	contentType, ok := allowedStaticExts[ext]
	if !ok {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}

	siteRoot, err := filepath.EvalSymlinks(s.cfg.SiteDir)
	if err != nil {
		writeErrorJSON(w, http.StatusNotFound, "site directory unavailable")
		return
	}
	candidate := filepath.Join(siteRoot, filepath.FromSlash(rel))
	if !isWithinDir(siteRoot, candidate) {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}

	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !isWithinDir(siteRoot, resolved) {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}
	info, err := os.Stat(resolved)
	if err != nil || info.IsDir() {
		writeErrorJSON(w, http.StatusNotFound, "not found")
		return
	}

	// Only after confirming the static file is a valid known asset, enforce GET/HEAD.
	// This ensures `POST /arbitrary-non-whitelisted-path` returns 404 rather than 405.
	if !allowReadOnlyMethod(w, r) {
		return
	}

	raw, err := os.ReadFile(resolved)
	if err != nil {
		writeErrorJSON(w, http.StatusInternalServerError, "failed to read static asset")
		return
	}
	if contentType == "" {
		contentType = mime.TypeByExtension(ext)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

func allowReadOnlyMethod(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	writeNoStoreJSON(w, http.StatusMethodNotAllowed, map[string]any{
		"error":   "method not allowed",
		"allowed": "GET, HEAD",
	})
	return false
}

func hasPathTraversalSegment(p string) bool {
	if p == "" {
		return false
	}
	if strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') {
		return true
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isWithinDir(baseDir, target string) bool {
	rel, err := filepath.Rel(baseDir, target)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	return true
}

func writeNoStoreJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErrorJSON(w http.ResponseWriter, status int, msg string) {
	writeNoStoreJSON(w, status, map[string]any{
		"error": msg,
	})
}
