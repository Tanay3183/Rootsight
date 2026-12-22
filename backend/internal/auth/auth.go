package auth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Tanay3183/Rootsight/backend/internal/httpx"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

type ctxKey string

const userIDKey ctxKey = "user_id"

type Claims struct {
	Email string `json:"email"`
	jwt.RegisteredClaims
}

type User struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	FullName string `json:"full_name"`
}

type Membership struct {
	OrgID   string `json:"org_id"`
	OrgName string `json:"org_name"`
	Role    string `json:"role"`
}

type Service struct {
	db        *pgxpool.Pool
	jwtSecret []byte
	tokenTTL  time.Duration
	limiter   *rateLimiter
}

func NewService(db *pgxpool.Pool, jwtSecret string) *Service {
	return &Service{
		db:        db,
		jwtSecret: []byte(jwtSecret),
		tokenTTL:  24 * time.Hour,
		limiter:   newRateLimiter(15, time.Minute),
	}
}

func (s *Service) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	mux.Handle("GET /api/v1/auth/me", s.RequireAuth(http.HandlerFunc(s.handleMe)))
}

func HashPassword(plain string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	return string(b), err
}

func CheckPassword(hash, plain string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}

func (s *Service) IssueToken(userID, email string) (string, error) {
	now := time.Now()
	claims := Claims{
		Email: email,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   userID,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.tokenTTL)),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.jwtSecret)
}

func (s *Service) ParseToken(tokenStr string) (*Claims, error) {
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(tokenStr, claims, func(t *jwt.Token) (any, error) {
		// Pin HS256 to prevent algorithm confusion attacks
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok || t.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("unexpected signing method")
		}
		return s.jwtSecret, nil
	})
	if err != nil || !token.Valid || claims.Subject == "" {
		return nil, errors.New("invalid token")
	}
	return claims, nil
}

func UserIDFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(userIDKey).(string)
	return id, ok && id != ""
}

func (s *Service) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get("Authorization")
		tokenStr, ok := strings.CutPrefix(raw, "Bearer ")
		if !ok || tokenStr == "" {
			httpx.WriteError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		claims, err := s.ParseToken(tokenStr)
		if err != nil {
			httpx.WriteError(w, http.StatusUnauthorized, "invalid or expired token")
			return
		}
		ctx := context.WithValue(r.Context(), userIDKey, claims.Subject)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Service) CheckOrgRole(ctx context.Context, userID, orgID string, allowed ...string) (string, error) {
	var role string
	err := s.db.QueryRow(ctx,
		`SELECT role FROM memberships WHERE org_id = $1 AND user_id = $2`,
		orgID, userID,
	).Scan(&role)
	return verifyRole(role, err, allowed)
}

func (s *Service) CheckProjectAccess(ctx context.Context, userID, projectID string, allowed ...string) (string, error) {
	var role string
	err := s.db.QueryRow(ctx,
		`SELECT m.role
		 FROM projects p
		 JOIN memberships m ON m.org_id = p.org_id
		 WHERE p.id = $1 AND m.user_id = $2`,
		projectID, userID,
	).Scan(&role)
	return verifyRole(role, err, allowed)
}

func verifyRole(role string, err error, allowed []string) (string, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errors.New("forbidden")
	}
	if err != nil {
		return "", err
	}
	if len(allowed) > 0 && !slices.Contains(allowed, role) {
		return "", errors.New("forbidden")
	}
	return role, nil
}

func (s *Service) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		FullName string `json:"full_name"`
		OrgName  string `json:"org_name"`
	}
	if err := httpx.ReadJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	req.FullName = strings.TrimSpace(req.FullName)
	req.OrgName = strings.TrimSpace(req.OrgName)
	if req.Email == "" || !strings.Contains(req.Email, "@") || len(req.Password) < 8 || req.FullName == "" {
		httpx.WriteError(w, http.StatusBadRequest, "valid email, full_name, and password (min 8 chars) required")
		return
	}
	if req.OrgName == "" {
		req.OrgName = req.FullName + "'s Workspace"
	}

	hash, err := HashPassword(req.Password)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "could not process password")
		return
	}

	ctx := r.Context()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var userID, orgID string
	err = tx.QueryRow(ctx,
		`INSERT INTO users (email, password_hash, full_name) VALUES ($1, $2, $3) RETURNING id`,
		req.Email, hash, req.FullName,
	).Scan(&userID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			httpx.WriteError(w, http.StatusConflict, "email already registered")
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := tx.QueryRow(ctx, `INSERT INTO organizations (name) VALUES ($1) RETURNING id`, req.OrgName).Scan(&orgID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO memberships (org_id, user_id, role) VALUES ($1, $2, 'owner')`,
		orgID, userID,
	); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}

	token, err := s.IssueToken(userID, req.Email)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "could not issue token")
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"token":  token,
		"user":   User{ID: userID, Email: req.Email, FullName: req.FullName},
		"org_id": orgID,
	})
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.limiter.allow(clientIP(r)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too many login attempts")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.ReadJSON(w, r, &req); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))

	var u User
	var hash string
	err := s.db.QueryRow(r.Context(),
		`SELECT id, email, full_name, password_hash FROM users WHERE email = $1`,
		req.Email,
	).Scan(&u.ID, &u.Email, &u.FullName, &hash)
	if err != nil || !CheckPassword(hash, req.Password) {
		httpx.WriteError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	token, err := s.IssueToken(u.ID, u.Email)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "could not issue token")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"token": token,
		"user":  u,
	})
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) {
	userID, _ := UserIDFromContext(r.Context())
	var u User
	if err := s.db.QueryRow(r.Context(),
		`SELECT id, email, full_name FROM users WHERE id = $1`, userID,
	).Scan(&u.ID, &u.Email, &u.FullName); err != nil {
		httpx.WriteError(w, http.StatusUnauthorized, "user not found")
		return
	}

	rows, err := s.db.Query(r.Context(),
		`SELECT o.id, o.name, m.role
		 FROM memberships m
		 JOIN organizations o ON o.id = m.org_id
		 WHERE m.user_id = $1`,
		userID,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer rows.Close()

	memberships := []Membership{}
	for rows.Next() {
		var m Membership
		if err := rows.Scan(&m.OrgID, &m.OrgName, &m.Role); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "database error")
			return
		}
		memberships = append(memberships, m)
	}
	if err := rows.Err(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "database error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u, "memberships": memberships})
}

type rateEntry struct {
	count   int
	resetAt time.Time
}

type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string]rateEntry
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, hits: make(map[string]rateEntry)}
}

func (l *rateLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.hits[key]
	if now.After(e.resetAt) {
		e = rateEntry{count: 0, resetAt: now.Add(l.window)}
	}
	if e.count >= l.limit {
		return false
	}
	e.count++
	l.hits[key] = e
	return true
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}
