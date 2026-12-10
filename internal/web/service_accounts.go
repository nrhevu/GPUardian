package web

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

// validateAllowedNodes checks that every ID names a registered server.
func (s *Server) validateAllowedNodes(nodes []string) error {
	for _, id := range nodes {
		if _, found, err := s.Registry.Get(strings.TrimSpace(id)); err != nil {
			return err
		} else if !found {
			return fmt.Errorf("allowed_nodes names an unknown server: %s", id)
		}
	}
	return nil
}

func (s *Server) createServiceAccount(w http.ResponseWriter, req createUserRequest) {
	if req.Password != "" {
		writeJSONError(w, http.StatusBadRequest, "a service account has no password")
		return
	}
	if err := s.validateAllowedNodes(req.AllowedNodes); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	user, err := s.Users.CreateService(req.Username, req.AllowedNodes, req.GPUQuota)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, user)
}

func (s *Server) updateServiceAccount(w http.ResponseWriter, req updateUserRequest) {
	if req.AllowedNodes != nil {
		if err := s.validateAllowedNodes(*req.AllowedNodes); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	user, err := s.Users.UpdateService(req.Username, ServiceAccountPatch{AllowedNodes: req.AllowedNodes, GPUQuota: req.GPUQuota, Disabled: req.Disabled})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, user)
}

type createServiceTokenRequest struct {
	Name       string   `json:"name"`
	Scopes     []string `json:"scopes"`
	ExpiryDays *int     `json:"expiry_days,omitempty"`
}

// handleServiceAccountTokens serves an admin's view of a service account's
// access tokens under /api/users/{username}/access-tokens.
func (s *Server) handleServiceAccountTokens(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/users/"), "/"), "/")
	if len(parts) < 2 || len(parts) > 3 || parts[1] != "access-tokens" {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	account, found, err := s.Users.Get(parts[0])
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !found || account.Role != RoleService {
		writeJSONError(w, http.StatusNotFound, "service account not found")
		return
	}
	switch {
	case len(parts) == 2 && r.Method == http.MethodGet:
		tokens, err := s.Users.ListAccessTokens(account.Username)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens, "supported_scopes": sortedServiceTokenScopes()})
	case len(parts) == 2 && r.Method == http.MethodPost:
		var req createServiceTokenRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		var expiresAt time.Time
		if req.ExpiryDays != nil {
			if *req.ExpiryDays < 1 || *req.ExpiryDays > accessTokenMaxServiceDays {
				writeJSONError(w, http.StatusBadRequest, "expiry_days must be between 1 and 3650, or omitted for no expiry")
				return
			}
			expiresAt = time.Now().UTC().Add(time.Duration(*req.ExpiryDays) * 24 * time.Hour)
		}
		token, err := s.Users.CreateServiceAccessToken(account.Username, req.Name, req.Scopes, expiresAt)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, token)
	case len(parts) == 3 && r.Method == http.MethodDelete:
		if err := s.Users.RevokeAccessToken(account.Username, parts[2]); err != nil {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
