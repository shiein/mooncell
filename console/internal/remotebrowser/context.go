package remotebrowser

import (
	"context"
	"encoding/json"
	"net/http"

	"mooncell/console/internal/browserproto"
)

type ctxKey struct{}

// Principal identifies the authenticated Mooncell login session injected by consoleapp.
// UserID binds authorization and session ownership to users.id (§5.3).
type Principal struct {
	UserID   int64
	Username string
	Role     string
	LeaseID  string
}

// IsAdmin reports whether p holds the Mooncell admin role.
func (p Principal) IsAdmin() bool {
	return p.Role == "admin"
}

// Valid reports whether p carries a valid non-zero UserID, Username, and LeaseID.
func (p Principal) Valid() bool {
	return p.UserID > 0 && p.Username != "" && p.LeaseID != ""
}

// WithSession attaches Principal to the request context.
func WithSession(r *http.Request, userID int64, username, role, leaseID string) *http.Request {
	p := Principal{
		UserID:   userID,
		Username: username,
		Role:     role,
		LeaseID:  leaseID,
	}
	return r.WithContext(context.WithValue(r.Context(), ctxKey{}, p))
}

// PrincipalFromContext extracts the authenticated Principal from the request.
func PrincipalFromContext(r *http.Request) (Principal, bool) {
	p, ok := r.Context().Value(ctxKey{}).(Principal)
	if !ok || !p.Valid() {
		return Principal{}, false
	}
	return p, true
}

// WriteError writes the §6.2 unified JSON error payload: {code, message, retryable}.
func WriteError(w http.ResponseWriter, status int, code, message string, retryable bool) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(browserproto.ErrorPayload{
		Code:      code,
		Message:   message,
		Retryable: retryable,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
