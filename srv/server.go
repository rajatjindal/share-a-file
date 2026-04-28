package srv

import (
	"crypto/rand"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"srv.exe.dev/db"
	"srv.exe.dev/db/dbgen"
)

const (
	maxFileSize = 100 * 1024 * 1024 // 100MB
	tokenBytes  = 24                // 48 hex chars
)

var validExpiries = map[string]time.Duration{
	"5m":  5 * time.Minute,
	"15m": 15 * time.Minute,
	"30m": 30 * time.Minute,
	"1h":  1 * time.Hour,
	"4h":  4 * time.Hour,
}

type Server struct {
	DB           *sql.DB
	Hostname     string
	TemplatesDir string
	StaticDir    string
	UploadsDir   string
}

func New(dbPath, hostname string) (*Server, error) {
	_, thisFile, _, _ := runtime.Caller(0)
	baseDir := filepath.Dir(thisFile)
	srv := &Server{
		Hostname:     hostname,
		TemplatesDir: filepath.Join(baseDir, "templates"),
		StaticDir:    filepath.Join(baseDir, "static"),
		UploadsDir:   filepath.Join(baseDir, "..", "uploads"),
	}
	if err := os.MkdirAll(srv.UploadsDir, 0755); err != nil {
		return nil, fmt.Errorf("create uploads dir: %w", err)
	}
	if err := srv.setUpDatabase(dbPath); err != nil {
		return nil, err
	}
	go srv.cleanupLoop()
	return srv, nil
}

func (s *Server) setUpDatabase(dbPath string) error {
	wdb, err := db.Open(dbPath)
	if err != nil {
		return fmt.Errorf("failed to open db: %w", err)
	}
	s.DB = wdb
	if err := db.RunMigrations(wdb); err != nil {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	return nil
}

func (s *Server) Serve(addr string) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("POST /api/share", s.handleCreateShare)
	mux.HandleFunc("PUT /api/upload/{token}", s.handleUpload)
	mux.HandleFunc("GET /d/{token}", s.handleDownload)
	mux.HandleFunc("GET /d/{token}/{filename}", s.handleDownload)
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.Dir(s.StaticDir))))
	slog.Info("starting server", "addr", addr)
	return http.ListenAndServe(addr, mux)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	baseURL := resolveBaseURL(r)
	data := map[string]string{"BaseURL": baseURL}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.renderTemplate(w, "index.html", data); err != nil {
		slog.Warn("render template", "error", err)
	}
}

type createShareRequest struct {
	Filename            string `json:"filename"`
	Expiry              string `json:"expiry"`
	DeleteAfterDownload bool   `json:"delete_after_download"`
}

type createShareResponse struct {
	Token       string `json:"token"`
	UploadURL   string `json:"upload_url"`
	UploadCurl  string `json:"upload_curl"`
	DownloadURL string `json:"download_url"`
	DownloadCurl string `json:"download_curl"`
	ExpiresAt   string `json:"expires_at"`
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request) {
	var req createShareRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if req.Filename == "" {
		http.Error(w, "filename is required", http.StatusBadRequest)
		return
	}
	if req.Expiry == "" {
		req.Expiry = "1h"
	}
	dur, ok := validExpiries[req.Expiry]
	if !ok {
		http.Error(w, "invalid expiry; choose 5m, 15m, 30m, 1h, or 4h", http.StatusBadRequest)
		return
	}

	token, err := generateToken()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	id, err := generateToken()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	now := time.Now()
	expiresAt := now.Add(dur)

	var deleteFlag int64
	if req.DeleteAfterDownload {
		deleteFlag = 1
	}

	q := dbgen.New(s.DB)
	err = q.CreateShare(r.Context(), dbgen.CreateShareParams{
		ID:                  id,
		Token:               token,
		Filename:            filepath.Base(req.Filename),
		ContentType:         "application/octet-stream",
		Size:                0,
		ExpiresAt:           expiresAt,
		DeleteAfterDownload: deleteFlag,
		CreatedAt:           now,
	})
	if err != nil {
		slog.Error("create share", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	baseURL := resolveBaseURL(r)
	safeFilename := filepath.Base(req.Filename)
	uploadURL := fmt.Sprintf("%s/api/upload/%s", baseURL, token)
	downloadURL := fmt.Sprintf("%s/d/%s/%s", baseURL, token, safeFilename)

	resp := createShareResponse{
		Token:        token,
		UploadURL:    uploadURL,
		UploadCurl:   fmt.Sprintf(`curl -X PUT -T "%s" "%s"`, safeFilename, uploadURL),
		DownloadURL:  downloadURL,
		DownloadCurl: fmt.Sprintf(`curl -OJ "%s"`, downloadURL),
		ExpiresAt:    expiresAt.Format(time.RFC3339),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}

	q := dbgen.New(s.DB)
	share, err := q.GetShareByToken(r.Context(), token)
	if err != nil {
		http.Error(w, "share not found", http.StatusNotFound)
		return
	}

	if time.Now().After(share.ExpiresAt) {
		http.Error(w, "share has expired", http.StatusGone)
		return
	}

	if share.Size > 0 {
		http.Error(w, "file already uploaded", http.StatusConflict)
		return
	}

	// Limit upload to 100MB
	r.Body = http.MaxBytesReader(w, r.Body, maxFileSize)

	dstPath := filepath.Join(s.UploadsDir, share.ID)
	f, err := os.Create(dstPath)
	if err != nil {
		slog.Error("create file", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	n, err := io.Copy(f, r.Body)
	if err != nil {
		os.Remove(dstPath)
		if strings.Contains(err.Error(), "http: request body too large") {
			http.Error(w, "file too large (max 100MB)", http.StatusRequestEntityTooLarge)
			return
		}
		slog.Error("copy upload", "error", err)
		http.Error(w, "upload failed", http.StatusInternalServerError)
		return
	}

	if n == 0 {
		os.Remove(dstPath)
		http.Error(w, "empty file", http.StatusBadRequest)
		return
	}

	// Detect content type
	f.Seek(0, 0)
	buf := make([]byte, 512)
	nn, _ := f.Read(buf)
	contentType := http.DetectContentType(buf[:nn])

	// Update DB with size and content type
	_, err = s.DB.ExecContext(r.Context(),
		"UPDATE shares SET size = ?, content_type = ? WHERE token = ?",
		n, contentType, token)
	if err != nil {
		slog.Error("update share size", "error", err)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":   true,
		"size": n,
	})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" {
		http.Error(w, "missing token", http.StatusBadRequest)
		return
	}

	q := dbgen.New(s.DB)
	share, err := q.GetShareByToken(r.Context(), token)
	if err != nil {
		http.Error(w, "share not found", http.StatusNotFound)
		return
	}

	if time.Now().After(share.ExpiresAt) {
		// Clean up expired file
		os.Remove(filepath.Join(s.UploadsDir, share.ID))
		q.DeleteShare(r.Context(), share.ID)
		http.Error(w, "share has expired", http.StatusGone)
		return
	}

	if share.Size == 0 {
		http.Error(w, "file not yet uploaded", http.StatusNotFound)
		return
	}

	if share.Downloaded != 0 && share.DeleteAfterDownload != 0 {
		http.Error(w, "file already downloaded (one-time share)", http.StatusGone)
		return
	}

	filePath := filepath.Join(s.UploadsDir, share.ID)
	f, err := os.Open(filePath)
	if err != nil {
		http.Error(w, "file not found on disk", http.StatusNotFound)
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", share.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, share.Filename))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", share.Size))

	io.Copy(w, f)

	// Mark as downloaded
	q.MarkDownloaded(r.Context(), token)

	// If delete-after-download, remove file
	if share.DeleteAfterDownload != 0 {
		os.Remove(filePath)
		q.DeleteShare(r.Context(), share.ID)
	}
}

func (s *Server) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	for range ticker.C {
		q := dbgen.New(s.DB)
		ids, err := q.DeleteExpiredShares(context.Background(), time.Now())
		if err != nil {
			slog.Warn("cleanup expired shares", "error", err)
			continue
		}
		for _, id := range ids {
			os.Remove(filepath.Join(s.UploadsDir, id))
			slog.Info("cleaned up expired share", "id", id)
		}
	}
}

func (s *Server) renderTemplate(w http.ResponseWriter, name string, data any) error {
	path := filepath.Join(s.TemplatesDir, name)
	tmpl, err := template.ParseFiles(path)
	if err != nil {
		return fmt.Errorf("parse template %q: %w", name, err)
	}
	if err := tmpl.Execute(w, data); err != nil {
		return fmt.Errorf("execute template %q: %w", name, err)
	}
	return nil
}

func resolveBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	return fmt.Sprintf("%s://%s", scheme, host)
}

func generateToken() (string, error) {
	b := make([]byte, tokenBytes)
	_, err := rand.Read(b)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
