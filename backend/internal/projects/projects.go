package projects

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Tanay3183/Rootsight/backend/internal/apikey"
	"github.com/Tanay3183/Rootsight/backend/internal/auth"
	"github.com/Tanay3183/Rootsight/backend/internal/httpx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var nonSlugChars = regexp.MustCompile(`[^a-z0-9]+`)

type Project struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	Name      string    `json:"name"`
	Slug      string    `json:"slug"`
	CreatedAt time.Time `json:"created_at"`
}

type ServiceRecord struct {
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	Name        string     `json:"name"`
	Environment string     `json:"environment"`
	LastSeenAt  *time.Time `json:"last_seen_at"`
	CreatedAt   time.Time  `json:"created_at"`
}

type APIKeyMeta struct {
	ID         string     `json:"id"`
	ProjectID  string     `json:"project_id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

type Service struct {
	db     *pgxpool.Pool
	auth   *auth.Service
	pepper string
}

func NewService(db *pgxpool.Pool, authSvc *auth.Service, pepper string) *Service {
	return &Service{db: db, auth: authSvc, pepper: pepper}
}

func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	wrap := s.auth.RequireAuth
	mux.Handle("GET /api/v1/projects", wrap(http.HandlerFunc(s.handleListProjects)))
	mux.Handle("POST /api/v1/projects", wrap(http.HandlerFunc(s.handleCreateProject)))
	mux.Handle("GET /api/v1/projects/{id}", wrap(http.HandlerFunc(s.handleGetProject)))
	mux.Handle("POST /api/v1/projects/{id}/services", wrap(http.HandlerFunc(s.handleCreateService)))
	mux.Handle("GET /api/v1/projects/{id}/api-keys", wrap(http.HandlerFunc(s.handleListAPIKeys)))
	mux.Handle("POST /api/v1/projects/{id}/api-keys", wrap(http.HandlerFunc(s.handleCreateAPIKey)))
	mux.Handle("DELETE /api/v1/projects/{id}/api-keys/{keyID}", wrap(http.HandlerFunc(s.handleRevokeAPIKey)))
	mux.Handle("POST /api/v1/projects/{id}/api-keys/{keyID}/rotate", wrap(http.HandlerFunc(s.handleRotateAPIKey)))
}

func (s *Service) handleListProjects(w http.ResponseWriter, r *http.Request) {
	userID, _ := auth.UserIDFromContext(r.Context())
	rows, err := s.db.Query(r.Context(),
		`SELECT p.id, p.org_id, p.name, p.slug, p.created_at
		 FROM projects p
		 JOIN memberships m ON m.org_id = p.org_id
		 WHERE m.user_id = $1
		 ORDER BY p.created_at DESC`,
		userID,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer rows.Close()

	projects := []Project{}
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.OrgID, &p.Name, &p.Slug, &p.CreatedAt); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "database error")
			return
		}
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"projects": projects})
}

func (s *Service) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	userID, _ := auth.UserIDFromContext(r.Context())
	var req struct {
		OrgID string `json:"org_id"`
		Name  string `json:"name"`
		Slug  string `json:"slug"`
	}
	if err := httpx.ReadJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		httpx.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	slug := slugify(req.Slug)
	if slug == "" {
		slug = slugify(req.Name)
	}
	if slug == "" {
		httpx.WriteError(w, http.StatusBadRequest, "valid project name or slug is required")
		return
	}

	ctx := r.Context()
	orgID := strings.TrimSpace(req.OrgID)
	if orgID == "" {
		err := s.db.QueryRow(ctx,
			`SELECT org_id FROM memberships WHERE user_id = $1 AND role IN ('owner', 'admin') ORDER BY created_at LIMIT 1`,
			userID,
		).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.WriteError(w, http.StatusForbidden, "no org with write access")
			return
		}
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "database error")
			return
		}
	} else if _, err := s.auth.CheckOrgRole(ctx, userID, orgID, "owner", "admin"); err != nil {
		writeAuthzErr(w, err)
		return
	}

	var p Project
	err := s.db.QueryRow(ctx,
		`INSERT INTO projects (org_id, name, slug) VALUES ($1, $2, $3)
		 RETURNING id, org_id, name, slug, created_at`,
		orgID, req.Name, slug,
	).Scan(&p.ID, &p.OrgID, &p.Name, &p.Slug, &p.CreatedAt)
	if err != nil {
		writeDBErr(w, err, "project name or slug already exists")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, p)
}

func (s *Service) handleGetProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, _ := auth.UserIDFromContext(ctx)
	projectID := r.PathValue("id")
	if _, err := s.auth.CheckProjectAccess(ctx, userID, projectID); err != nil {
		writeAuthzErr(w, err)
		return
	}

	var p Project
	if err := s.db.QueryRow(ctx,
		`SELECT id, org_id, name, slug, created_at FROM projects WHERE id = $1`, projectID,
	).Scan(&p.ID, &p.OrgID, &p.Name, &p.Slug, &p.CreatedAt); err != nil {
		writeDBErr(w, err, "project not found")
		return
	}

	services, err := s.listServices(ctx, projectID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	keys, err := s.listAPIKeys(ctx, projectID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"project":  p,
		"services": services,
		"api_keys": keys,
	})
}

func (s *Service) handleCreateService(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, _ := auth.UserIDFromContext(ctx)
	projectID := r.PathValue("id")
	if _, err := s.auth.CheckProjectAccess(ctx, userID, projectID, "owner", "admin"); err != nil {
		writeAuthzErr(w, err)
		return
	}

	var req struct {
		Name        string `json:"name"`
		Environment string `json:"environment"`
	}
	if err := httpx.ReadJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Environment = strings.TrimSpace(req.Environment)
	if req.Name == "" {
		httpx.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}
	if req.Environment == "" {
		req.Environment = "production"
	}

	var svc ServiceRecord
	err := s.db.QueryRow(ctx,
		`INSERT INTO services (project_id, name, environment) VALUES ($1, $2, $3)
		 RETURNING id, project_id, name, environment, last_seen_at, created_at`,
		projectID, req.Name, req.Environment,
	).Scan(&svc.ID, &svc.ProjectID, &svc.Name, &svc.Environment, &svc.LastSeenAt, &svc.CreatedAt)
	if err != nil {
		writeDBErr(w, err, "service already exists in this environment")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, svc)
}

func (s *Service) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, _ := auth.UserIDFromContext(ctx)
	projectID := r.PathValue("id")
	if _, err := s.auth.CheckProjectAccess(ctx, userID, projectID); err != nil {
		writeAuthzErr(w, err)
		return
	}
	keys, err := s.listAPIKeys(ctx, projectID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"api_keys": keys})
}

func (s *Service) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, _ := auth.UserIDFromContext(ctx)
	projectID := r.PathValue("id")
	if _, err := s.auth.CheckProjectAccess(ctx, userID, projectID, "owner", "admin"); err != nil {
		writeAuthzErr(w, err)
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.ReadJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		httpx.WriteError(w, http.StatusBadRequest, "name is required")
		return
	}

	raw, prefix, hash, err := apikey.Generate(s.pepper)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "could not generate key")
		return
	}

	var meta APIKeyMeta
	err = s.db.QueryRow(ctx,
		`INSERT INTO api_keys (project_id, name, prefix, key_hash) VALUES ($1, $2, $3, $4)
		 RETURNING id, project_id, name, prefix, created_at, last_used_at, revoked_at`,
		projectID, req.Name, prefix, hash,
	).Scan(&meta.ID, &meta.ProjectID, &meta.Name, &meta.Prefix, &meta.CreatedAt, &meta.LastUsedAt, &meta.RevokedAt)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	// Plaintext key is returned once and never stored
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"api_key": meta, "key": raw})
}

func (s *Service) handleRevokeAPIKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, _ := auth.UserIDFromContext(ctx)
	projectID := r.PathValue("id")
	keyID := r.PathValue("keyID")
	if _, err := s.auth.CheckProjectAccess(ctx, userID, projectID, "owner", "admin"); err != nil {
		writeAuthzErr(w, err)
		return
	}

	tag, err := s.db.Exec(ctx,
		`UPDATE api_keys SET revoked_at = now()
		 WHERE id = $1 AND project_id = $2 AND revoked_at IS NULL`,
		keyID, projectID,
	)
	if err != nil {
		writeDBErr(w, err, "invalid key id")
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.WriteError(w, http.StatusNotFound, "active api key not found")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

func (s *Service) handleRotateAPIKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	userID, _ := auth.UserIDFromContext(ctx)
	projectID := r.PathValue("id")
	keyID := r.PathValue("keyID")
	if _, err := s.auth.CheckProjectAccess(ctx, userID, projectID, "owner", "admin"); err != nil {
		writeAuthzErr(w, err)
		return
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var name string
	err = tx.QueryRow(ctx,
		`UPDATE api_keys SET revoked_at = now()
		 WHERE id = $1 AND project_id = $2 AND revoked_at IS NULL
		 RETURNING name`,
		keyID, projectID,
	).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteError(w, http.StatusNotFound, "active api key not found")
		return
	}
	if err != nil {
		writeDBErr(w, err, "invalid key id")
		return
	}

	raw, prefix, hash, err := apikey.Generate(s.pepper)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "could not generate key")
		return
	}
	var meta APIKeyMeta
	err = tx.QueryRow(ctx,
		`INSERT INTO api_keys (project_id, name, prefix, key_hash) VALUES ($1, $2, $3, $4)
		 RETURNING id, project_id, name, prefix, created_at, last_used_at, revoked_at`,
		projectID, name, prefix, hash,
	).Scan(&meta.ID, &meta.ProjectID, &meta.Name, &meta.Prefix, &meta.CreatedAt, &meta.LastUsedAt, &meta.RevokedAt)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"api_key": meta, "key": raw})
}

func (s *Service) listServices(ctx context.Context, projectID string) ([]ServiceRecord, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, name, environment, last_seen_at, created_at
		 FROM services WHERE project_id = $1 ORDER BY name, environment`,
		projectID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []ServiceRecord{}
	for rows.Next() {
		var srec ServiceRecord
		if err := rows.Scan(&srec.ID, &srec.ProjectID, &srec.Name, &srec.Environment, &srec.LastSeenAt, &srec.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, srec)
	}
	return out, rows.Err()
}

func (s *Service) listAPIKeys(ctx context.Context, projectID string) ([]APIKeyMeta, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, project_id, name, prefix, created_at, last_used_at, revoked_at
		 FROM api_keys WHERE project_id = $1 ORDER BY created_at DESC`,
		projectID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []APIKeyMeta{}
	for rows.Next() {
		var k APIKeyMeta
		if err := rows.Scan(&k.ID, &k.ProjectID, &k.Name, &k.Prefix, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonSlugChars.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func writeAuthzErr(w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid id format")
		return
	}
	if err.Error() == "forbidden" {
		httpx.WriteError(w, http.StatusForbidden, "forbidden")
		return
	}
	httpx.WriteError(w, http.StatusInternalServerError, "database error")
}

func writeDBErr(w http.ResponseWriter, err error, conflictMsg string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			httpx.WriteError(w, http.StatusConflict, conflictMsg)
			return
		case "22P02":
			httpx.WriteError(w, http.StatusBadRequest, "invalid id format")
			return
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.WriteError(w, http.StatusNotFound, "not found")
		return
	}
	httpx.WriteError(w, http.StatusInternalServerError, "database error")
}
